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
DROP TABLE IF EXISTS package_revision_resources;
DROP TABLE IF EXISTS prr_resource_versions;

DROP TABLE IF EXISTS resources;

DROP TABLE IF EXISTS resource_blobs;

DROP TABLE IF EXISTS package_revisions;
DROP FUNCTION IF EXISTS check_package_revisions_columns;
DROP TRIGGER IF EXISTS package_revisions_columns on package_revisions;
DROP FUNCTION IF EXISTS check_package_revisions_delete;
DROP TRIGGER IF EXISTS package_revisions_delete on package_revisions;

DROP TABLE IF EXISTS packages;
DROP FUNCTION IF EXISTS check_immutable_packages_columns;
DROP TRIGGER IF EXISTS immutable_packages_columns on packages;

DROP TABLE IF EXISTS repositories;
DROP FUNCTION IF EXISTS check_immutable_repositories_columns;
DROP TRIGGER IF EXISTS immutable_repositories_columns on repositories;
