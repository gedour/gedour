// Package watch serves watches and their credentials over the API, with per-kind validation.
package watch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"
)

// Watch kinds.
const (
	KindGitHubRepo       = "github_repo"
	KindGitHubPR         = "github_pr"
	KindGitHubIssue      = "github_issue"
	KindGitHubDiscussion = "github_discussion"
	KindGitHubSchedules  = "github_schedules"
	KindGitLabProject    = "gitlab_project"
	KindGitLabMR         = "gitlab_mr"
	KindOCITags          = "oci_tags"
)

// Credential kinds.
const (
	CredGitHubToken   = "github_token"
	CredGitLabToken   = "gitlab_token"
	CredRegistryBasic = "registry_basic"
)

// Kinds lists the watch kinds in display order.
var Kinds = []string{KindGitHubRepo, KindGitHubPR, KindGitHubIssue, KindGitHubDiscussion, KindGitHubSchedules, KindGitLabProject, KindGitLabMR, KindOCITags}

// CredentialKinds lists the credential kinds.
var CredentialKinds = []string{CredGitHubToken, CredGitLabToken, CredRegistryBasic}

// CredentialKindFor is the only credential kind a watch of this kind accepts.
func CredentialKindFor(kind string) string {
	switch kind {
	case KindGitHubRepo, KindGitHubPR, KindGitHubIssue, KindGitHubDiscussion, KindGitHubSchedules:
		return CredGitHubToken
	case KindGitLabProject, KindGitLabMR:
		return CredGitLabToken
	default:
		return CredRegistryBasic
	}
}

const (
	defaultGitHubAPI = "https://api.github.com"
	defaultGitLab    = "https://gitlab.com"
	dockerHub        = "docker.io"
	maxTagRegex      = 256
)

// GitHubRepoConfig is the normalized config of a github_repo watch.
type GitHubRepoConfig struct {
	Repo               string `json:"repo"`
	IncludePrereleases bool   `json:"include_prereleases"`
	APIURL             string `json:"api_url"`
	// omitempty: a config with the boxes off stays as stored before them, so saving it unchanged is no retarget.
	NewIssues      bool `json:"new_issues,omitempty"`
	NewPRs         bool `json:"new_prs,omitempty"`
	NewDiscussions bool `json:"new_discussions,omitempty"`
	Advisories     bool `json:"advisories,omitempty"`
	// Releases is stored only when false (Config drops true): writing true into every config would make an unchanged save a change.
	Releases *bool `json:"releases,omitempty"`
}

// ReleasesOn reports the releases box, on unless stored false.
func (c GitHubRepoConfig) ReleasesOn() bool { return c.Releases == nil || *c.Releases }

// GitHubPRConfig is the normalized config of a github_pr watch.
type GitHubPRConfig struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	APIURL string `json:"api_url"`
	// omitempty like the github_repo boxes: a box-off config stays as stored before it.
	Reactions bool `json:"reactions,omitempty"`
}

// GitHubIssueConfig is the normalized config of a github_issue watch: an alias, so it validates exactly like github_pr's.
type GitHubIssueConfig = GitHubPRConfig

// GitHubDiscussionConfig is the normalized config of a github_discussion watch, validated like github_pr's.
type GitHubDiscussionConfig = GitHubPRConfig

// GitHubSchedulesConfig is the normalized config of a github_schedules watch.
type GitHubSchedulesConfig struct {
	Repo   string `json:"repo"`
	APIURL string `json:"api_url"`
	// AliveOn is the runs status that counts as proof of life: success or completed.
	AliveOn    string `json:"alive_on"`
	MissedRuns int    `json:"missed_runs"`
	WarnDays   int    `json:"warn_days"`
	AutoEnable bool   `json:"auto_enable"`
}

// GitLabProjectConfig is the normalized config of a gitlab_project watch.
type GitLabProjectConfig struct {
	BaseURL string `json:"base_url"`
	Project string `json:"project"`
	// omitempty: a box-off config stays as stored before it, so saving it unchanged is no retarget.
	NewMRs bool `json:"new_mrs,omitempty"`
	// Releases is stored only when false (Config drops true): writing true into every config would make an unchanged save a change.
	Releases *bool `json:"releases,omitempty"`
}

// ReleasesOn reports the releases box, on unless stored false.
func (c GitLabProjectConfig) ReleasesOn() bool { return c.Releases == nil || *c.Releases }

// GitLabMRConfig is the normalized config of a gitlab_mr watch.
type GitLabMRConfig struct {
	BaseURL string `json:"base_url"`
	Project string `json:"project"`
	IID     int    `json:"iid"`
}

// OCITagsConfig is the normalized config of an oci_tags watch.
type OCITagsConfig struct {
	Registry   string `json:"registry"`
	Repository string `json:"repository"`
	TagRegex   string `json:"tag_regex,omitempty"`
	SemverOnly bool   `json:"semver_only"`
}

var (
	// GitHub logins: alphanumerics and single hyphens; repository names add '.' and '_'.
	githubRepoRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)
	// GitLab namespaces nest: group/sub/project, segments never start with '-' (that is the /-/ route marker).
	gitlabProjectRe = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.-]*(?:/[A-Za-z0-9_.][A-Za-z0-9_.-]*)+$`)
	registryRe      = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?(?::[0-9]{1,5})?$`)
	// OCI distribution spec repository name grammar.
	ociRepoRe = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$`)
)

// defaultHosts need no watch of the owner's for a key to target them, with no path and on their own kind only: docker.io and ghcr.io redirect a chosen path to other hosts, and a GitHub or GitLab kind's path holds a key's repo or project.
var defaultHosts = map[string][]string{
	KindGitHubRepo:       {"api.github.com"},
	KindGitHubPR:         {"api.github.com"},
	KindGitHubIssue:      {"api.github.com"},
	KindGitHubDiscussion: {"api.github.com"},
	KindGitHubSchedules:  {"api.github.com"},
	KindGitLabProject:    {"gitlab.com"},
	KindGitLabMR:         {"gitlab.com"},
	KindOCITags:          {dockerHub, "ghcr.io"},
}

func isDefaultHost(target string) bool {
	for _, hosts := range defaultHosts {
		if slices.Contains(hosts, target) {
			return true
		}
	}
	return false
}

// targetOf returns the field of a normalized config that decides where the worker sends requests, and its value.
func targetOf(cfg map[string]any) (field, raw string) {
	for _, f := range []string{"api_url", "base_url", "registry"} {
		if s, ok := cfg[f].(string); ok {
			return f, s
		}
	}
	return "", ""
}

// boxKeys only add requests to the same target: changing them is no retarget.
var boxKeys = []string{"new_issues", "new_prs", "new_discussions", "advisories", "new_mrs"}

// thresholdKeys change how a github_schedules state reads, not where it comes from: a retarget would re-report every broken workflow.
var thresholdKeys = []string{"alive_on", "missed_runs", "warn_days", "auto_enable"}

// sameTarget compares two normalized configs, the boxes left out.
func sameTarget(a, b map[string]any) bool {
	strip := func(m map[string]any) map[string]any {
		out := maps.Clone(m)
		for _, k := range slices.Concat(boxKeys, thresholdKeys) {
			delete(out, k)
		}
		// Not in boxKeys: reactions before the first run only shift the baseline, so checking it is not due now.
		delete(out, "reactions")
		// Not in boxKeys either: releases is on when absent, off when false.
		delete(out, "releases")
		return out
	}
	return reflect.DeepEqual(strip(a), strip(b))
}

// boxChecked reports a box going from off to on: the run that baselines it must come before the items it should report.
func boxChecked(before, next map[string]any) bool {
	if before["releases"] == false && next["releases"] != false {
		return true
	}
	for _, k := range boxKeys {
		if next[k] == true && before[k] != true {
			return true
		}
	}
	return false
}

// comparableTarget is a target's host, non-default port and path.
// Security: only ASCII folds. unicode.ToLower maps U+0130 to i and U+212A to k, and the HTTP client would resolve that homoglyph elsewhere; a non-ASCII host compares as saved, with no IDNA.
func comparableTarget(raw string) string {
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	host := strings.TrimSuffix(strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, u.Hostname()), ".")
	if port := u.Port(); port != "" && (u.Scheme != "https" || port != "443") && (u.Scheme != "http" || port != "80") {
		host = net.JoinHostPort(host, port)
	}
	return host + strings.TrimRight(u.EscapedPath(), "/")
}

// fieldErrors collects field-level problems located under a base path such as "body.config".
type fieldErrors struct {
	base string
	errs []error
}

func (f *fieldErrors) add(field, msg string, value any) {
	loc := f.base
	if field != "" {
		loc += "." + field
	}
	f.errs = append(f.errs, &huma.ErrorDetail{Location: loc, Message: msg, Value: value})
}

// validator checks and normalizes watch configs; httpHosts may be reached over plain http.
type validator struct {
	httpHosts []string
}

// Config checks raw against kind's schema and returns its normalized form (defaults filled), or
// field errors located under "body.config".
func (v validator) Config(kind string, raw map[string]any) (map[string]any, []error) {
	fe := &fieldErrors{base: "body.config"}
	target := newConfig(kind)
	if target == nil {
		fe.base = "body.kind"
		fe.add("", "unknown kind, want one of "+strings.Join(Kinds, ", "), kind)
		return nil, fe.errs
	}
	if !decodeStrict(raw, target, fe) {
		return nil, fe.errs
	}
	switch c := target.(type) {
	case *GitHubRepoConfig:
		c.Repo = v.repo(c.Repo, fe)
		c.APIURL = v.url("api_url", c.APIURL, defaultGitHubAPI, fe)
		if c.ReleasesOn() {
			c.Releases = nil
		} else if !c.NewIssues && !c.NewPRs && !c.NewDiscussions && !c.Advisories {
			fe.add("releases", "check releases or another box: the watch would watch nothing", false)
		}
	case *GitHubPRConfig:
		c.Repo = v.repo(c.Repo, fe)
		c.APIURL = v.url("api_url", c.APIURL, defaultGitHubAPI, fe)
		positive("number", c.Number, fe)
	case *GitHubSchedulesConfig:
		c.Repo = v.repo(c.Repo, fe)
		c.APIURL = v.url("api_url", c.APIURL, defaultGitHubAPI, fe)
		githubSchedules(c, raw, fe)
	case *GitLabProjectConfig:
		c.BaseURL = v.url("base_url", c.BaseURL, defaultGitLab, fe)
		c.Project = project(c.Project, fe)
		if c.ReleasesOn() {
			c.Releases = nil
		} else if !c.NewMRs {
			fe.add("releases", "check releases or another box: the watch would watch nothing", false)
		}
	case *GitLabMRConfig:
		c.BaseURL = v.url("base_url", c.BaseURL, defaultGitLab, fe)
		c.Project = project(c.Project, fe)
		positive("iid", c.IID, fe)
	case *OCITagsConfig:
		ociTags(c, fe)
	}
	if len(fe.errs) > 0 {
		return nil, fe.errs
	}
	b, _ := json.Marshal(target)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out, nil
}

func newConfig(kind string) any {
	switch kind {
	case KindGitHubRepo:
		return &GitHubRepoConfig{}
	case KindGitHubPR:
		return &GitHubPRConfig{}
	case KindGitHubIssue:
		return &GitHubIssueConfig{}
	case KindGitHubDiscussion:
		return &GitHubDiscussionConfig{}
	case KindGitHubSchedules:
		return &GitHubSchedulesConfig{}
	case KindGitLabProject:
		return &GitLabProjectConfig{}
	case KindGitLabMR:
		return &GitLabMRConfig{}
	case KindOCITags:
		return &OCITagsConfig{}
	}
	return nil
}

func jsonName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	return name
}

// ConfigFields lists each kind's config fields, from the structs, for a reader with no schema of config to go on.
func ConfigFields() string {
	kinds := make([]string, 0, len(Kinds))
	for _, kind := range Kinds {
		t := reflect.TypeOf(newConfig(kind)).Elem()
		names := make([]string, 0, t.NumField())
		for i := range t.NumField() {
			names = append(names, jsonName(t.Field(i)))
		}
		kinds = append(kinds, kind+": "+strings.Join(names, ", "))
	}
	return strings.Join(kinds, "; ")
}

var typeNames = map[reflect.Kind]string{reflect.String: "a string", reflect.Bool: "true or false", reflect.Int: "an integer"}

// decodeStrict maps raw onto target, reporting each unknown key and each mistyped field.
func decodeStrict(raw map[string]any, target any, fe *fieldErrors) bool {
	known := map[string]bool{}
	t := reflect.TypeOf(target).Elem()
	for i := range t.NumField() {
		known[jsonName(t.Field(i))] = true
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !known[k] {
			fe.add(k, "unknown field", nil)
		}
	}
	if len(fe.errs) > 0 {
		return false
	}
	b, err := json.Marshal(raw)
	if err != nil {
		fe.add("", "not a JSON object", nil)
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(target); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) {
			fe.add(te.Field, "expected "+typeNames[te.Type.Kind()], nil)
		} else {
			fe.add("", err.Error(), nil)
		}
		return false
	}
	return true
}

func (v validator) repo(s string, fe *fieldErrors) string {
	s = strings.TrimSpace(s)
	_, name, _ := strings.Cut(s, "/")
	if !githubRepoRe.MatchString(s) || name == "." || name == ".." {
		fe.add("repo", `expected "owner/name", e.g. golang/go`, s)
	}
	return s
}

func project(s string, fe *fieldErrors) string {
	s = strings.Trim(strings.TrimSpace(s), "/")
	if len(s) > 255 || !gitlabProjectRe.MatchString(s) {
		fe.add("project", `expected a project path "group/project" or "group/sub/project"`, s)
	}
	return s
}

func positive(field string, n int, fe *fieldErrors) {
	if n <= 0 {
		fe.add(field, "must be a positive integer", n)
	}
}

// url checks an API base URL: https, or http for an allowlisted host; no credentials, query or fragment.
func (v validator) url(field, raw, fallback string, fe *fieldErrors) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Host == "" || u.Opaque != "":
		fe.add(field, "expected an absolute URL, e.g. "+fallback, raw)
	case u.User != nil:
		fe.add(field, "must not carry credentials; attach a credential instead", nil)
	// On the raw string: url.Parse reads an empty query or fragment as none, yet a trailing ? or # cuts the collector's own path.
	case strings.ContainsAny(raw, "?#"):
		fe.add(field, "must not have a query or fragment", raw)
	case u.Scheme == "https":
	case u.Scheme == "http" && slices.Contains(v.httpHosts, strings.ToLower(u.Hostname())):
	default:
		fe.add(field, "must use https", raw)
	}
	return strings.TrimRight(raw, "/")
}

func githubSchedules(c *GitHubSchedulesConfig, raw map[string]any, fe *fieldErrors) {
	if c.AliveOn == "" {
		c.AliveOn = "success"
	}
	if c.AliveOn != "success" && c.AliveOn != "completed" {
		fe.add("alive_on", `expected "success" or "completed"`, c.AliveOn)
	}
	// On the raw key: 0 is out of range, not a request for the default.
	if _, ok := raw["missed_runs"]; !ok {
		c.MissedRuns = 3
	}
	if c.MissedRuns < 1 || c.MissedRuns > 10 {
		fe.add("missed_runs", "must be between 1 and 10", c.MissedRuns)
	}
	if c.WarnDays < 0 || c.WarnDays > 30 {
		fe.add("warn_days", "must be between 0 and 30", c.WarnDays)
	}
}

// autoEnableError refuses auto_enable on a watch with no credential: the re-enable call needs a token with Actions write.
func autoEnableError(cfg map[string]any, credentialed bool) error {
	if cfg["auto_enable"] != true || credentialed {
		return nil
	}
	return &huma.ErrorDetail{Location: "body.config.auto_enable", Message: "needs a credential: attach a github_token with Actions write", Value: true}
}

// autoEnableKeyError refuses an API key an auto_enable a session did not approve: upstream writes with the owner's token go
// only to the repository and with the credential a session turned it on for.
func autoEnableKeyError(cfg map[string]any, approved bool) error {
	if cfg["auto_enable"] != true || approved {
		return nil
	}
	return huma.Error403Forbidden("an API key cannot turn auto_enable on, nor change the repository or credential it writes with: do it in the UI",
		&huma.ErrorDetail{Location: "body.config.auto_enable", Message: "re-enables workflows with your token: only a signed-in session sets where", Value: true})
}

func ociTags(c *OCITagsConfig, fe *fieldErrors) {
	c.Registry = strings.ToLower(strings.TrimSpace(c.Registry))
	// With :443 left on, registryBase reaches the web host docker.io, not registry-1.docker.io.
	switch strings.TrimSuffix(c.Registry, ":443") {
	case dockerHub, "index.docker.io", "registry-1.docker.io", "registry.hub.docker.com":
		c.Registry = dockerHub
	}
	if c.Registry == "" {
		c.Registry = dockerHub
	}
	if !registryRe.MatchString(c.Registry) {
		fe.add("registry", "expected a registry host, e.g. ghcr.io or registry.example.com:5000", c.Registry)
	}
	c.Repository = strings.Trim(strings.TrimSpace(c.Repository), "/")
	// Docker Hub's official images live under library/: "postgres" is "library/postgres".
	if c.Registry == dockerHub && c.Repository != "" && !strings.Contains(c.Repository, "/") {
		c.Repository = "library/" + c.Repository
	}
	if len(c.Repository) > 255 || !ociRepoRe.MatchString(c.Repository) {
		fe.add("repository", "expected a lowercase repository path, e.g. library/postgres", c.Repository)
	}
	if len(c.TagRegex) > maxTagRegex {
		fe.add("tag_regex", fmt.Sprintf("at most %d characters", maxTagRegex), nil)
	} else if _, err := regexp.Compile(c.TagRegex); err != nil {
		fe.add("tag_regex", "invalid regular expression: "+err.Error(), c.TagRegex)
	}
}
