# Logged deviations

Review findings deliberately left unfixed, with the reason and the guard that would close them.

| Date | Finding | Reason | Guard if picked up |
|---|---|---|---|
| 2026-12-21 | The postgres image is pinned in three places (`compose.yaml`, `pkg/testpg/testpg.go`, `deploy/k8s/test/postgres.yaml`) with nothing enforcing they match. | Dependabot now ignores postgres majors, so only a partial manual bump can split them. | A Go test comparing the three image references. |
