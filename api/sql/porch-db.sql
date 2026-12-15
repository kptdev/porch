/*
Copyright 2024-2026 The kpt Authors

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
CREATE TABLE IF NOT EXISTS repositories (
    k8s_name_space  TEXT NOT NULL CHECK (k8s_name_space != ''),
    k8s_name        TEXT NOT NULL CHECK (k8s_name != ''),
    directory       TEXT NOT NULL,
    default_ws_name TEXT NOT NULL,
    meta            TEXT NOT NULL,
    spec            TEXT NOT NULL,
    updated         TIMESTAMP,
    updatedby       TEXT,
    deployment      BOOLEAN,
    PRIMARY KEY (k8s_name_space, k8s_name)
);

CREATE OR REPLACE FUNCTION check_immutable_repositories_columns() RETURNS trigger
    LANGUAGE plpgsql AS
$BODY$
BEGIN
    IF NEW.directory != OLD.directory OR NEW.default_ws_name != OLD.default_ws_name THEN
        RAISE EXCEPTION 'create or update not allowed on immutable columns "directory" and "default_ws_name"';
    END IF;
    RETURN NEW;
END;
$BODY$;

CREATE OR REPLACE TRIGGER immutable_repositories_columns
   BEFORE UPDATE ON repositories FOR EACH ROW
   EXECUTE PROCEDURE check_immutable_repositories_columns();

CREATE TABLE IF NOT EXISTS packages (
    k8s_name_space TEXT NOT NULL CHECK (k8s_name_space != ''),
    k8s_name       TEXT NOT NULL CHECK (k8s_name != ''),
    repo_k8s_name  TEXT NOT NULL,
    package_path   TEXT NOT NULL,
    meta           TEXT NOT NULL,
    spec           TEXT NOT NULL,
    updated        TIMESTAMP NOT NULL,
    updatedby      TEXT NOT NULL,
    PRIMARY KEY (k8s_name_space, k8s_name),
    CONSTRAINT fk_repository
        FOREIGN KEY (k8s_name_space, repo_k8s_name)
        REFERENCES repositories (k8s_name_space, k8s_name)
        ON DELETE CASCADE
);

CREATE OR REPLACE FUNCTION check_immutable_packages_columns() RETURNS trigger
    LANGUAGE plpgsql AS
$BODY$
BEGIN
    IF NEW.repo_k8s_name != OLD.repo_k8s_name OR NEW.package_path != OLD.package_path THEN
        RAISE EXCEPTION 'create or create or update not allowed on immutable columns "repo_k8s_name" and "package_path"';
    END IF;
    RETURN NEW;
END;
$BODY$;

CREATE OR REPLACE TRIGGER immutable_packages_columns
   BEFORE UPDATE ON packages FOR EACH ROW
   EXECUTE PROCEDURE check_immutable_packages_columns();

CREATE TABLE IF NOT EXISTS package_revisions (
    k8s_name_space   TEXT NOT NULL CHECK (k8s_name_space != ''),
    k8s_name         TEXT NOT NULL CHECK (k8s_name != ''),
    package_k8s_name TEXT NOT NULL,
    revision         INTEGER NOT NULL,
    meta             TEXT NOT NULL,
    spec             TEXT NOT NULL,
    updated          TIMESTAMP NOT NULL,
    updatedby        TEXT NOT NULL,
    lifecycle        TEXT CHECK (lifecycle IN ('Draft', 'Proposed', 'Published', 'DeletionProposed')) NOT NULL,
    ext_pr_id        TEXT NOT NULL,
    latest           BOOLEAN NOT NULL DEFAULT FALSE,
    tasks            TEXT NOT NULL,
    kptfile_status   TEXT NOT NULL DEFAULT '{}',
    resources_size   BIGINT NOT NULL DEFAULT 0,
    upstream_ref_name TEXT NOT NULL DEFAULT '',
    last_pushed_db_updated       TIMESTAMP,
    PRIMARY KEY (k8s_name_space, k8s_name),
    CONSTRAINT fk_package
        FOREIGN KEY (k8s_name_space, package_k8s_name)
        REFERENCES packages (k8s_name_space, k8s_name)
        ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_package_revisions_upstream_ref
    ON package_revisions (k8s_name_space, upstream_ref_name)
    WHERE upstream_ref_name != '' AND revision != -1;

CREATE INDEX IF NOT EXISTS idx_package_revisions_pkg_revdesc
    ON package_revisions (k8s_name_space, package_k8s_name, revision DESC);

CREATE INDEX IF NOT EXISTS idx_package_revisions_lifecycle
    ON package_revisions (lifecycle);

CREATE INDEX IF NOT EXISTS idx_package_revisions_latest_partial
    ON package_revisions (k8s_name_space, package_k8s_name)
    WHERE latest = true;

CREATE INDEX IF NOT EXISTS idx_packages_repo
    ON packages (k8s_name_space, repo_k8s_name);

-- Supports filtering LIST by package name only (porchctl --name), which matches
-- split_part(k8s_name, '.', -1) = 'package' instead of an unindexable LIKE.
CREATE INDEX IF NOT EXISTS idx_packages_k8s_name_pkg
    ON packages (k8s_name_space, split_part(k8s_name, '.', -1));

-- Serve label filtering via @> containment for arbitrary keys.
CREATE INDEX IF NOT EXISTS idx_pr_spec_pkgmeta_labels_gin
    ON package_revisions USING gin ((spec::jsonb->'packageMetadata'->'labels'));
CREATE INDEX IF NOT EXISTS idx_pr_meta_labels_gin
    ON package_revisions USING gin ((meta::jsonb->'labels'));

-- Serve workspace-only LIST by indexing the workspace extracted as the suffix
-- after "<package_k8s_name>." (preserves dotted workspaces).
CREATE INDEX IF NOT EXISTS idx_pr_k8s_name_workspace
    ON package_revisions (k8s_name_space, substring(k8s_name from length(package_k8s_name)+2));

CREATE OR REPLACE FUNCTION check_package_revisions_columns() RETURNS trigger
    LANGUAGE plpgsql AS
$BODY$
DECLARE
    lifecycle_draft             CONSTANT VARCHAR(5)  := 'Draft';
    lifecycle_proposed          CONSTANT VARCHAR(8)  := 'Proposed';
    lifecycle_published         CONSTANT VARCHAR(9)  := 'Published';
    lifecycle_deletion_proposed CONSTANT VARCHAR(16) := 'DeletionProposed';

    count_revisions INTEGER;
    latest_revision INTEGER;
BEGIN
    IF NEW.package_k8s_name != OLD.package_k8s_name THEN
        RAISE EXCEPTION 'create or update not allowed on immutable column "package_k8s_name"';
    END IF;

    IF NEW.revision < -1 OR OLD.revision < -1 THEN
        RAISE EXCEPTION 'create or update not allowed on column "revision", revisions of less than -1 are not allowed';
    END IF;

    -- Package revisions in external repositories with uncontrolled revisions must always be 'Published' and cannot have lifecycle changes
    IF NEW.revision = -1 OR OLD.revision = -1 THEN
        IF NOT (NEW.lifecycle = lifecycle_published OR NEW.lifecycle = lifecycle_deletion_proposed) OR NOT (OLD.lifecycle = lifecycle_published OR OLD.lifecycle = lifecycle_deletion_proposed) THEN
            RAISE EXCEPTION 'create or update not allowed on column "lifecycle", lifecycle of % illegal, package revision has revision -1', NEW.lifecycle;
        ELSE
            return NEW;
        END IF;
    END IF;

    -- Package revisions with revision 0 are draft package revisions
    IF NEW.revision = 0 THEN
        IF OLD.revision != 0 THEN
            RAISE EXCEPTION 'create or update not allowed on column "revision", update of revision from % to zero is illegal', OLD.revision;
        END IF;

        IF NOT (NEW.lifecycle = lifecycle_draft OR NEW.lifecycle = lifecycle_proposed) OR NOT (OLD.lifecycle = lifecycle_draft OR OLD.lifecycle = lifecycle_proposed) THEN
            RAISE EXCEPTION 'create or update not allowed on column "revision", revision value of 0 is only allowed on when lifecycle is Draft or Proposed';
        END IF;

        return NEW;
    END IF;

    IF NEW.lifecycle = lifecycle_draft THEN
        RAISE EXCEPTION 'create or update not allowed on column "revision", revision of % on drafts is illegal', NEW.revision;
    END IF;

    IF NEW.revision = OLD.revision THEN
        IF NEW.lifecycle = OLD.lifecycle THEN
            return NEW;
        END IF;

        IF NEW.lifecycle = lifecycle_published OR NEW.lifecycle = lifecycle_deletion_proposed THEN
            return NEW;
        END IF;

        RAISE EXCEPTION 'create or update not allowed on column "lifecycle", change from % to % is illegal', OLD.lifecycle, NEW.lifecycle;
    END IF;

    IF OLD.revision != 0 THEN
        RAISE EXCEPTION 'create or update not allowed on column "revision", update of revision from % to % is illegal', OLD.revision, NEW.revision;
    END IF;

    IF OLD.lifecycle != lifecycle_proposed AND OLD.lifecycle != lifecycle_draft THEN
        RAISE EXCEPTION 'create or update not allowed on column "revision", lifecycle % is not Draft or Proposed', OLD.lifecycle;
    END IF;

    count_revisions := (SELECT COUNT(revision) FROM package_revisions WHERE k8s_name_space = NEW.k8s_name_space AND package_k8s_name = NEW.package_k8s_name AND revision = NEW.revision);
    IF count_revisions > 0 THEN
       RAISE EXCEPTION 'create or update not allowed on column "revision", revision % already exists', NEW.revision;
    END IF;

    latest_revision := (SELECT MAX(revision) FROM package_revisions WHERE k8s_name_space = NEW.k8s_name_space AND package_k8s_name = NEW.package_k8s_name AND revision > 0);

    IF NEW.lifecycle = lifecycle_published AND NEW.revision > 0 AND (latest_revision IS NULL OR NEW.revision >= latest_revision) THEN
        UPDATE package_revisions SET latest = FALSE WHERE k8s_name_space = NEW.k8s_name_space AND package_k8s_name = NEW.package_k8s_name AND latest;
        NEW.latest = TRUE;
    END IF;

    RETURN NEW;
END;
$BODY$;

CREATE OR REPLACE TRIGGER package_revisions_columns
   BEFORE INSERT OR UPDATE ON package_revisions FOR EACH ROW
   EXECUTE PROCEDURE check_package_revisions_columns();

CREATE OR REPLACE FUNCTION check_package_revisions_delete() RETURNS trigger
    LANGUAGE plpgsql AS
$BODY$
DECLARE
    lifecycle_published         CONSTANT VARCHAR(9)  := 'Published';
    lifecycle_deletion_proposed CONSTANT VARCHAR(16) := 'DeletionProposed';

    latest_revision INTEGER;
BEGIN
    latest_revision := (SELECT MAX(revision) FROM package_revisions WHERE k8s_name_space = OLD.k8s_name_space AND package_k8s_name = OLD.package_k8s_name AND revision > 0);
    IF latest_revision IS NOT NULL THEN
        UPDATE package_revisions SET latest = TRUE WHERE k8s_name_space = OLD.k8s_name_space AND package_k8s_name = OLD.package_k8s_name AND revision = latest_revision AND (lifecycle = lifecycle_published OR lifecycle = lifecycle_deletion_proposed);
    END IF;
    RETURN OLD;
END;
$BODY$;

CREATE OR REPLACE TRIGGER package_revisions_delete
   AFTER DELETE ON package_revisions FOR EACH ROW
   EXECUTE PROCEDURE check_package_revisions_delete();

-- File contents of package revisions, stored once per distinct content (content addressed).
-- content_hash is the SHA-256 of the UTF-8 bytes of value. Rows are referenced by resources.content_hash.
-- There is deliberately no foreign key from resources: blobs shared by many package revisions would turn
-- every write into a lock on a hot row. Orphaned blobs are removed by the periodic sweep in dbcache.
CREATE TABLE IF NOT EXISTS resource_blobs (
    content_hash BYTEA     PRIMARY KEY CHECK (octet_length(content_hash) = 32),
    value        TEXT      NOT NULL,
    created      TIMESTAMP NOT NULL DEFAULT now()
);

-- Maps each file of a package revision to its content in resource_blobs.
CREATE TABLE IF NOT EXISTS resources (
    k8s_name_space TEXT NOT NULL CHECK (k8s_name_space != ''),
    k8s_name       TEXT NOT NULL CHECK (k8s_name != ''),
    revision       INTEGER NOT NULL,
    resource_key   TEXT NOT NULL CHECK (resource_key != ''),
    content_hash   BYTEA NOT NULL,
    PRIMARY KEY (k8s_name_space, k8s_name, resource_key),
    CONSTRAINT fk_package_rev
        FOREIGN KEY (k8s_name_space, k8s_name)
        REFERENCES package_revisions (k8s_name_space, k8s_name)
        ON DELETE CASCADE
);

-- Lets the blob sweep find unreferenced blobs without scanning resources.
CREATE INDEX IF NOT EXISTS idx_resources_content_hash ON resources (content_hash);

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
