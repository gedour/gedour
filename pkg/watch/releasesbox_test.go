package watch

import "testing"

// 022-AC15: the releases box is no retarget either way, and checking it back (stored false to absent) is due now.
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
}
