-- The gitlab_release watch kind becomes gitlab_project: rows, the kind CHECK and the literal in saved rule filters.
-- +goose Up
-- Rules before watches: the lock order of AGENTS.md. Literal match only (the three expr quote styles).
UPDATE rules SET filter = replace(replace(replace(filter,
        '"gitlab_release"', '"gitlab_project"'), '''gitlab_release''', '''gitlab_project'''), '`gitlab_release`', '`gitlab_project`')
    WHERE filter LIKE '%gitlab_release%';
ALTER TABLE watches DROP CONSTRAINT watches_kind_check;
UPDATE watches SET kind = 'gitlab_project' WHERE kind = 'gitlab_release';
ALTER TABLE watches ADD CONSTRAINT watches_kind_check
    CHECK (kind IN ('github_repo', 'github_pr', 'github_issue', 'github_discussion', 'github_schedules', 'gitlab_project', 'gitlab_mr', 'oci_tags'));

-- +goose Down
UPDATE rules SET filter = replace(replace(replace(filter,
        '"gitlab_project"', '"gitlab_release"'), '''gitlab_project''', '''gitlab_release'''), '`gitlab_project`', '`gitlab_release`')
    WHERE filter LIKE '%gitlab_project%';
ALTER TABLE watches DROP CONSTRAINT watches_kind_check;
UPDATE watches SET kind = 'gitlab_release' WHERE kind = 'gitlab_project';
ALTER TABLE watches ADD CONSTRAINT watches_kind_check
    CHECK (kind IN ('github_repo', 'github_pr', 'github_issue', 'github_discussion', 'github_schedules', 'gitlab_release', 'gitlab_mr', 'oci_tags'));
