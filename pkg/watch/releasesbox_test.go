package watch

import "testing"

// 022-AC15, 024-AC4: the releases and new_mrs boxes are no retarget either way, and checking them is due now.
func TestReleasesBoxToggle(t *testing.T) {
	on := map[string]any{"repo": "a/b", "api_url": "https://api.github.com", "include_prereleases": false, "new_issues": true}
	off := map[string]any{"repo": "a/b", "api_url": "https://api.github.com", "include_prereleases": false, "new_issues": true, "releases": false}
	if !sameTarget(on, off) || !sameTarget(off, on) {
		t.Fatal("toggling releases retargets")
	}
	if !boxChecked(off, on) {
		t.Fatal("checking releases is not due now")
	}
	if boxChecked(on, off) || boxChecked(off, off) || boxChecked(on, on) {
		t.Fatal("unchecking or keeping releases is due now")
	}

	glBase := map[string]any{"project": "a/b", "base_url": "https://gitlab.com"}
	glMRs := map[string]any{"project": "a/b", "base_url": "https://gitlab.com", "new_mrs": true}
	glNoRel := map[string]any{"project": "a/b", "base_url": "https://gitlab.com", "new_mrs": true, "releases": false}
	if !sameTarget(glBase, glMRs) || !sameTarget(glMRs, glNoRel) || !sameTarget(glBase, glNoRel) {
		t.Fatal("toggling gitlab_project boxes retargets")
	}
	if !boxChecked(glBase, glMRs) || !boxChecked(glNoRel, glMRs) {
		t.Fatal("checking new_mrs or releases is not due now")
	}
	if boxChecked(glMRs, glBase) || boxChecked(glMRs, glNoRel) || boxChecked(glMRs, glMRs) {
		t.Fatal("unchecking or keeping gitlab_project boxes is due now")
	}
}
