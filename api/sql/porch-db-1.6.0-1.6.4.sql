/*
Copyright 2026 The kpt Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

ALTER TABLE package_revisions
    ADD COLUMN IF NOT EXISTS last_pushed_db_updated TIMESTAMP;

CREATE INDEX IF NOT EXISTS idx_packages_k8s_name_pkg
    ON packages (k8s_name_space, split_part(k8s_name, '.', -1));
CREATE INDEX IF NOT EXISTS idx_pr_spec_pkgmeta_labels_gin
    ON package_revisions USING gin ((spec::jsonb->'packageMetadata'->'labels'));
CREATE INDEX IF NOT EXISTS idx_pr_meta_labels_gin
    ON package_revisions USING gin ((meta::jsonb->'labels'));
CREATE INDEX IF NOT EXISTS idx_pr_k8s_name_workspace
    ON package_revisions (k8s_name_space, substring(k8s_name from length(package_k8s_name)+2));

-- Deduplicate package revision file contents.
--
-- Before: resources(k8s_name_space, k8s_name, revision, resource_key, resource_value) held every file of
-- every package revision in full, so identical files in many revisions or clones were stored many times.
-- After:  resources holds a SHA-256 content_hash per file, and resource_blobs holds each distinct content once.
--
-- The hash is sha256(convert_to(resource_value, 'UTF8')), which matches sha256.Sum256([]byte(value)) in Go.
-- Requires PostgreSQL 11 or later (built-in sha256()) and a UTF8 database.
--
-- This drops resources.resource_value, so Porch (server and controllers) must be stopped while it runs and
-- started again on the new version afterwards. Run it with psql WITHOUT -1/--single-transaction, because
-- VACUUM FULL cannot run inside a transaction block.

CREATE TABLE IF NOT EXISTS resource_blobs (
    content_hash BYTEA     PRIMARY KEY CHECK (octet_length(content_hash) = 32),
    value        TEXT      NOT NULL,
    created      TIMESTAMP NOT NULL DEFAULT now()
);

ALTER TABLE resources ADD COLUMN IF NOT EXISTS content_hash BYTEA;

-- Only runs if the old column still exists, so the script can be re-run after a partial failure.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.columns
               WHERE table_name = 'resources' AND column_name = 'resource_value'
                 AND table_schema = current_schema()) THEN
        INSERT INTO resource_blobs (content_hash, value)
            SELECT DISTINCT ON (h) h, v
            FROM (SELECT sha256(convert_to(resource_value, 'UTF8')) AS h, resource_value AS v
                  FROM resources) s
            ON CONFLICT (content_hash) DO NOTHING;

        UPDATE resources SET content_hash = sha256(convert_to(resource_value, 'UTF8'))
            WHERE content_hash IS NULL;

        ALTER TABLE resources ALTER COLUMN content_hash SET NOT NULL;
        ALTER TABLE resources DROP COLUMN resource_value;
    END IF;
END
$$;

CREATE INDEX IF NOT EXISTS idx_resources_content_hash ON resources (content_hash);

-- Dropping a column does not give the disk space back; rewrite the table so the old values are released.
VACUUM FULL resources;
ANALYZE resources;
ANALYZE resource_blobs;

-- v1alpha2 PackageRevisionResources content store.
-- Coexists with legacy `resources` table (v1alpha1). No breaking changes.

CREATE TABLE IF NOT EXISTS package_revision_resources (
    k8s_name_space TEXT NOT NULL CHECK (k8s_name_space != ''),
    k8s_name       TEXT NOT NULL CHECK (k8s_name != ''),
    resource_key   TEXT NOT NULL CHECK (resource_key != ''),
    resource_value TEXT NOT NULL,
    PRIMARY KEY (k8s_name_space, k8s_name, resource_key)
);

-- Render-request coordination token per PR (not related to PackageRevision.revision field).
-- Used as render-request annotation token in v1alpha2 render handshake.
-- store_only_lifecycle marks an unpushed Draft or Proposed revision that exists only in
-- this store (push-drafts-to-git disabled). NULL means git owns it. It is a marker, not
-- a copy of the lifecycle (the CRD and git remain the record), and is cleared on publish.
CREATE TABLE IF NOT EXISTS prr_resource_versions (
    k8s_name_space TEXT NOT NULL CHECK (k8s_name_space != ''),
    k8s_name       TEXT NOT NULL CHECK (k8s_name != ''),
    resource_version TEXT NOT NULL,
    store_only_lifecycle TEXT CHECK (store_only_lifecycle IN ('Draft', 'Proposed')),
    PRIMARY KEY (k8s_name_space, k8s_name)
);

CREATE INDEX IF NOT EXISTS idx_prr_resources_lookup 
    ON package_revision_resources (k8s_name_space, k8s_name);

CREATE INDEX IF NOT EXISTS idx_prr_resource_versions_namespace
    ON prr_resource_versions (k8s_name_space);

-- Partial index: store-only revisions are few, so listing them stays cheap.
CREATE INDEX IF NOT EXISTS idx_prr_resource_versions_store_only
    ON prr_resource_versions (k8s_name_space)
    WHERE store_only_lifecycle IS NOT NULL;

-- Index of which package revisions use which upstream package revisions.
-- Derived from package content and rebuilt from it, never a source of truth.
-- One row per dependent edge. Each row is owned by the API version that wrote it (source).
-- There is no foreign key to package_revisions, so a v1alpha2 writer can share the table.
CREATE TABLE IF NOT EXISTS package_dependents (
    k8s_name_space TEXT NOT NULL CHECK (k8s_name_space != ''),
    upstream_key   TEXT NOT NULL CHECK (upstream_key != ''),
    dependent      TEXT NOT NULL CHECK (dependent != ''),
    path           TEXT NOT NULL,
    source         TEXT NOT NULL CHECK (source != ''),
    PRIMARY KEY (k8s_name_space, upstream_key, dependent, path, source)
);

CREATE INDEX IF NOT EXISTS idx_package_dependents_dependent
    ON package_dependents (k8s_name_space, dependent, source);

-- Records which version of the extraction logic built the index, per source.
CREATE TABLE IF NOT EXISTS package_dependents_state (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
