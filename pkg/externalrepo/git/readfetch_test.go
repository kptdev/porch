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

package git

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	porchapi "github.com/kptdev/porch/api/porch/v1alpha1"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	"github.com/kptdev/porch/pkg/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// readFetchFixture serves a remote and opens handles on it, each with its own clone.
type readFetchFixture struct {
	address string
	dir     string
}

func newReadFetchFixture(t *testing.T) readFetchFixture {
	t.Helper()
	dir := t.TempDir()
	_, address := ServeGitRepository(t, filepath.Join("testdata", "trivial-repository.tar"), filepath.Join(dir, "remote"))
	return readFetchFixture{address: address, dir: dir}
}

// open opens a handle with its own clone under clone.
func (f readFetchFixture) open(t *testing.T, clone string, skipReadFetch, skipDraftPush bool) *gitRepository {
	t.Helper()
	opts := testGitRepositoryOptions()
	opts.SkipReadFetch = skipReadFetch
	opts.SkipDraftPush = skipDraftPush
	repo, err := OpenRepository(context.Background(), "repo", "default", &configapi.GitRepository{Repo: f.address}, false,
		filepath.Join(f.dir, clone), opts)
	require.NoError(t, err)
	return repo.(*gitRepository)
}

func publish(t *testing.T, repo *gitRepository, pkg string) {
	t.Helper()
	ctx := context.Background()
	draft, err := repo.CreatePackageRevisionDraft(ctx, &porchapi.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec:       porchapi.PackageRevisionSpec{PackageName: pkg, WorkspaceName: "v1", RepositoryName: "repo"},
	})
	require.NoError(t, err)
	// A tag without a Kptfile is not listed as a package.
	require.NoError(t, draft.UpdateResources(ctx, &porchapi.PackageRevisionResources{
		Spec: porchapi.PackageRevisionResourcesSpec{Resources: map[string]string{"Kptfile": Kptfile}},
	}, &porchapi.Task{Type: porchapi.TaskTypeInit, Init: &porchapi.PackageInitTaskSpec{Description: pkg}}))
	require.NoError(t, draft.UpdateLifecycle(ctx, porchapi.PackageRevisionLifecyclePublished))
	_, err = repo.ClosePackageRevisionDraft(ctx, draft, 1)
	require.NoError(t, err)
}

func hasPackage(t *testing.T, repo *gitRepository, pkg string, fresh bool) bool {
	t.Helper()
	revs, err := repo.ListPackageRevisions(context.Background(), repository.ListPackageRevisionFilter{Fresh: fresh})
	require.NoError(t, err)
	for _, r := range revs {
		if r.Key().PkgKey.Package == pkg {
			return true
		}
	}
	return false
}

func TestSkipReadFetchServesListingsFromLocalClone(t *testing.T) {
	f := newReadFetchFixture(t)
	reader := f.open(t, "reader", true, false)
	writer := f.open(t, "writer", false, false)

	publish(t, writer, "external")

	assert.False(t, hasPackage(t, reader, "external", false), "a plain listing does not fetch")
	reader.sharedDir.lastFetch.Store(0)
	assert.True(t, hasPackage(t, reader, "external", true), "a Fresh listing fetches")
}

func TestSkipReadFetchRefreshPicksUpExternalChanges(t *testing.T) {
	f := newReadFetchFixture(t)
	reader := f.open(t, "reader", true, false)
	writer := f.open(t, "writer", false, false)

	publish(t, writer, "external")
	require.NoError(t, reader.Refresh(context.Background()))

	assert.True(t, hasPackage(t, reader, "external", false))
}

func TestSkipReadFetchSeesOwnPushWithoutFetch(t *testing.T) {
	f := newReadFetchFixture(t)
	repo := f.open(t, "repo", true, false)

	publish(t, repo, "own")
	repo.sharedDir.lastFetch.Store(0)

	assert.True(t, hasPackage(t, repo, "own", false), "a push updates the local refs")
	assert.Zero(t, repo.sharedDir.lastFetch.Load(), "the listing did not fetch")
}

func TestFreshListingIsCoalesced(t *testing.T) {
	// Widen the window so a slow publish cannot outlast it.
	defer func(prev time.Duration) { freshFetchMaxAge = prev }(freshFetchMaxAge)
	freshFetchMaxAge = time.Hour

	f := newReadFetchFixture(t)
	reader := f.open(t, "reader", true, false)
	writer := f.open(t, "writer", false, false)

	reader.sharedDir.lastFetch.Store(0)
	require.False(t, hasPackage(t, reader, "late", true))
	publish(t, writer, "late")

	assert.False(t, hasPackage(t, reader, "late", true), "a Fresh listing within the window reuses the last fetch")
}

func TestConcurrentFreshListingsShareOneFetch(t *testing.T) {
	defer func(prev time.Duration) { freshFetchMaxAge = prev }(freshFetchMaxAge)
	freshFetchMaxAge = time.Hour

	f := newReadFetchFixture(t)
	// Count fetches: each one starts with an upload-pack ref advertisement.
	target, err := url.Parse(f.address)
	require.NoError(t, err)
	var fetches atomic.Int32
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: target.Scheme, Host: target.Host})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/info/refs") && req.URL.Query().Get("service") == "git-upload-pack" {
			fetches.Add(1)
		}
		proxy.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	f.address = srv.URL + target.Path
	repo := f.open(t, "repo", true, false)

	repo.sharedDir.lastFetch.Store(0)
	fetches.Store(0)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			_, err := repo.ListPackageRevisions(context.Background(), repository.ListPackageRevisionFilter{Fresh: true})
			assert.NoError(t, err)
		})
	}
	wg.Wait()

	assert.Equal(t, int32(1), fetches.Load(), "concurrent Fresh listings share one fetch")
}

func TestDefaultHandleFetchesOnEveryListing(t *testing.T) {
	f := newReadFetchFixture(t)
	reader := f.open(t, "reader", false, false)
	writer := f.open(t, "writer", false, false)

	publish(t, writer, "external")

	assert.True(t, hasPackage(t, reader, "external", false), "without SkipReadFetch every listing fetches")
}

func TestStoreOnlyCloseMakesNoNetworkCall(t *testing.T) {
	f := newReadFetchFixture(t)
	repo := f.open(t, "repo", true, true)
	ctx := context.Background()

	draft, err := repo.CreatePackageRevisionDraft(ctx, &porchapi.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec:       porchapi.PackageRevisionSpec{PackageName: "draft", WorkspaceName: "ws", RepositoryName: "repo"},
	})
	require.NoError(t, err)
	require.NoError(t, draft.UpdateResources(ctx, &porchapi.PackageRevisionResources{
		Spec: porchapi.PackageRevisionResourcesSpec{Resources: map[string]string{"Kptfile": Kptfile}},
	}, &porchapi.Task{Type: porchapi.TaskTypeInit, Init: &porchapi.PackageInitTaskSpec{}}))

	repo.sharedDir.lastFetch.Store(0)
	_, err = repo.ClosePackageRevisionDraft(ctx, draft, 0)
	require.NoError(t, err)

	assert.Zero(t, repo.sharedDir.lastFetch.Load(), "no pre-push fetch for a close that pushes nothing")
}

// A delete pushes no new refs, only a deletion; the empty-push shortcut must not skip it.
func TestDeleteOnlyPushReachesRemote(t *testing.T) {
	f := newReadFetchFixture(t)
	repo := f.open(t, "repo", true, false)
	other := f.open(t, "other", false, false)
	publish(t, repo, "gone")
	require.True(t, hasPackage(t, other, "gone", false))

	revs, err := repo.ListPackageRevisions(context.Background(), repository.ListPackageRevisionFilter{})
	require.NoError(t, err)
	deleted := false
	for _, r := range revs {
		if r.Key().PkgKey.Package == "gone" {
			require.NoError(t, repo.DeletePackageRevision(context.Background(), r))
			deleted = true
		}
	}
	require.True(t, deleted)

	assert.False(t, hasPackage(t, other, "gone", false), "the delete was pushed")
}

func TestListingReturnsFetchError(t *testing.T) {
	f := newReadFetchFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // a cancelled context makes the fetch fail

	for _, tc := range []struct {
		name          string
		skipReadFetch bool
		fresh         bool
	}{
		{name: "default handle", skipReadFetch: false, fresh: false},
		{name: "Fresh listing on a skip-fetch handle", skipReadFetch: true, fresh: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := f.open(t, tc.name, tc.skipReadFetch, false)
			repo.repoOperationRetryAttempts = 1
			repo.sharedDir.lastFetch.Store(0)

			_, err := repo.ListPackageRevisions(ctx, repository.ListPackageRevisionFilter{Fresh: tc.fresh})
			assert.Error(t, err, "a failed fetch is not hidden behind a stale listing")
		})
	}
}
