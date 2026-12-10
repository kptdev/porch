// Copyright 2026 The kpt Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package resourceblobs is the shared, driver-neutral part of content-addressed file storage. resource_blobs holds
// each distinct file content once, keyed by its SHA-256, and every table in Referrers maps files to that content.
// Callers run the statements built here through their own database driver.
package resourceblobs

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/kptdev/porch/api/porch/key"
	"k8s.io/klog/v2"
)

const (
	// Environment variables that override the sweep timings, as Go durations (for example "30s"). They exist so
	// tests can see a sweep happen without waiting; production should keep the defaults.
	envSweepInterval = "PORCH_DB_BLOB_SWEEP_INTERVAL"
	envSweepGrace    = "PORCH_DB_BLOB_SWEEP_GRACE"

	defaultSweepInterval = 10 * time.Minute
	defaultSweepGrace    = 10 * time.Minute

	// minSweepGrace keeps an override from leaving writers too little time; see Timings.TouchAfter.
	minSweepGrace    = 10 * time.Second
	minSweepInterval = time.Second

	// SweepBatch bounds how many blobs one sweep statement deletes, to keep locks short.
	SweepBatch = 1000

	// InsertMaxRows and insertMaxValueBytes bound one bulk insert statement.
	InsertMaxRows       = 1000
	insertMaxValueBytes = 4 * 1024 * 1024

	// JoinOn joins a referrer table aliased r to the content of each file, exposed as b.value. Prefix it with JOIN
	// or LEFT JOIN.
	JoinOn = "resource_blobs b ON b.content_hash = r.content_hash"
)

// Timings controls when unreferenced blobs are removed.
type Timings struct {
	// Interval is how often each Porch process sweeps unreferenced blobs.
	Interval time.Duration
	// Grace is the minimum age of an unreferenced blob before the sweep removes it.
	Grace time.Duration
}

// DefaultTimings returns the production sweep timings.
func DefaultTimings() Timings {
	return Timings{Interval: defaultSweepInterval, Grace: defaultSweepGrace}
}

// TouchAfter is how old a reused blob must be before a writer refreshes its created time. The sweep is only safe
// if TouchAfter plus the longest write transaction is less than Grace, so it is half the grace.
func (t Timings) TouchAfter() time.Duration {
	return t.Grace / 2
}

// MaxWriteDuration bounds a transaction that writes blobs or mappings: half of the remaining grace/2, leaving a
// margin for the commit.
func (t Timings) MaxWriteDuration() time.Duration {
	return t.Grace / 4
}

// TimingsFromEnv reads the sweep timing overrides. A missing, malformed or too small value is logged and replaced
// by its default, so a bad setting can never shorten the grace below the safe minimum.
func TimingsFromEnv() Timings {
	return Timings{
		Interval: durationFromEnv(envSweepInterval, defaultSweepInterval, minSweepInterval),
		Grace:    durationFromEnv(envSweepGrace, defaultSweepGrace, minSweepGrace),
	}
}

func durationFromEnv(name string, def, minimum time.Duration) time.Duration {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < minimum {
		klog.Warningf("Invalid %s value %q (must be a duration of at least %v), using default %v", name, raw, minimum, def)
		return def
	}
	klog.Infof("%s set to %v", name, d)
	return d
}

// ErrContentMissing means a file of a package revision points at content that is not stored. Reads report it
// instead of silently leaving the file out.
var ErrContentMissing = errors.New("package revision file content is missing")

// ContentMissingError wraps ErrContentMissing with the file and package revision.
func ContentMissingError(prk key.PackageRevisionKey, resourceKey string) error {
	return fmt.Errorf("%w: file %q of package revision %+v", ErrContentMissing, resourceKey, prk)
}

// Hash returns the SHA-256 of a file's content. It matches sha256(convert_to(value, 'UTF8')) in SQL, which the
// 1.6.0-1.6.4 migration uses to hash existing rows.
func Hash(value string) []byte {
	sum := sha256.Sum256([]byte(value))
	return sum[:]
}

// WritePlan is the difference between the files a package revision should have and the files stored.
type WritePlan struct {
	// ChangedKeys and ChangedHashes are the files that are new or whose content changed, index for index.
	ChangedKeys   []string
	ChangedHashes [][]byte
	// Blobs are the distinct contents those files need, keyed by string(hash).
	Blobs map[string]string
	// RemovedKeys are stored files that the package revision no longer has.
	RemovedKeys []string
}

// PlanWrite compares the desired files with the stored content hashes. It does no I/O.
func PlanWrite(existing map[string][]byte, desired map[string]string) WritePlan {
	plan := WritePlan{Blobs: make(map[string]string)}
	for resourceKey, resourceValue := range desired {
		hash := Hash(resourceValue)
		if old, found := existing[resourceKey]; found && bytes.Equal(old, hash) {
			continue
		}
		plan.ChangedKeys = append(plan.ChangedKeys, resourceKey)
		plan.ChangedHashes = append(plan.ChangedHashes, hash)
		plan.Blobs[string(hash)] = resourceValue
	}
	for resourceKey := range existing {
		if _, found := desired[resourceKey]; !found {
			plan.RemovedKeys = append(plan.RemovedKeys, resourceKey)
		}
	}
	return plan
}

// Statement is one SQL statement and its arguments, for the caller to run in its own transaction.
type Statement struct {
	SQL  string
	Args []any
}

// upsertSQL stamps blobs with statement_timestamp(), not now(): now() is the transaction start, which can be long
// before the upsert when the caller waited for a lock, and would leave a refreshed blob already old to the sweep.
const upsertSQL = `INSERT INTO resource_blobs (content_hash, value, created)
				SELECT h, v, statement_timestamp() FROM unnest($1::bytea[], $2::text[]) AS t(h, v)
				ON CONFLICT (content_hash) DO UPDATE SET created = statement_timestamp()
				WHERE resource_blobs.created < statement_timestamp() - make_interval(secs => $3::double precision)`

// UpsertStatements stores blobs, keyed by string(hash). A blob that already exists is left alone unless it is older
// than touchAfter, in which case its created time is refreshed so the sweep cannot remove it before the caller
// commits the mapping that references it. Blobs are inserted in hash order across all statements, so concurrent
// writers lock rows in the same order and cannot deadlock.
func UpsertStatements(blobs map[string]string, touchAfter time.Duration) []Statement {
	if len(blobs) == 0 {
		return nil
	}
	hashes, values := sortedBlobs(blobs)
	var stmts []Statement
	for _, chunk := range blobChunks(values) {
		stmts = append(stmts, Statement{
			SQL:  upsertSQL,
			Args: []any{hashes[chunk[0]:chunk[1]], values[chunk[0]:chunk[1]], touchAfter.Seconds()},
		})
	}
	return stmts
}

// sortedBlobs flattens blobs into hash-ordered slices that line up index for index.
func sortedBlobs(blobs map[string]string) ([][]byte, []string) {
	hashes := make([][]byte, 0, len(blobs))
	for h := range blobs {
		hashes = append(hashes, []byte(h))
	}
	sort.Slice(hashes, func(i, j int) bool { return bytes.Compare(hashes[i], hashes[j]) < 0 })
	values := make([]string, len(hashes))
	for i, h := range hashes {
		values[i] = blobs[string(h)]
	}
	return hashes, values
}

// blobChunks splits values into [start, end) runs of at most InsertMaxRows blobs and about insertMaxValueBytes of
// content. A blob larger than the byte bound gets a run of its own.
func blobChunks(values []string) [][2]int {
	var chunks [][2]int
	start, chunkBytes := 0, 0
	for i, v := range values {
		if i > start && (i-start >= InsertMaxRows || chunkBytes+len(v) > insertMaxValueBytes) {
			chunks = append(chunks, [2]int{start, i})
			start, chunkBytes = i, 0
		}
		chunkBytes += len(v)
	}
	if start < len(values) {
		chunks = append(chunks, [2]int{start, len(values)})
	}
	return chunks
}

// Referrers returns every table that has a content_hash column pointing into resource_blobs. The sweep treats a
// blob as in use if any of them references it, so a table that stores content_hash and is missing here loses its
// content to the sweep. Add a table here in the same change that gives it a content_hash column.
func Referrers() []string {
	return []string{"resources", "package_revision_resources"}
}

// SweepSQL builds the sweep statement for the given referrer tables, which must come from Referrers, never from
// input. Its arguments are the grace in seconds and the batch size.
func SweepSQL(referrers []string) string {
	var notReferenced strings.Builder
	for _, table := range referrers {
		fmt.Fprintf(&notReferenced, "\n\t\t\t\t\tAND NOT EXISTS (SELECT 1 FROM %s r WHERE r.content_hash = b.content_hash)", table)
	}
	// The age check is repeated in the outer WHERE on purpose: if a writer refreshes a blob after the inner
	// select picked it, PostgreSQL re-evaluates the outer condition on the updated row and skips the delete.
	return fmt.Sprintf(`DELETE FROM resource_blobs
				WHERE created < now() - make_interval(secs => $1::double precision)
				AND content_hash IN (
					SELECT b.content_hash FROM resource_blobs b
					WHERE b.created < now() - make_interval(secs => $1::double precision)%s
					LIMIT $2)`, notReferenced.String())
}

// ExistingReferrersSQL returns the referrers that exist in the current schema, so a database that never got a
// referrer table (for example a v1alpha1-only install) is swept by the tables it has. Its argument is a text[]
// of table names.
const ExistingReferrersSQL = `SELECT t FROM unnest($1::text[]) AS t WHERE to_regclass(t) IS NOT NULL ORDER BY t`
