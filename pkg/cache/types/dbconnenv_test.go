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

package cachetypes

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildDBCacheDataSource(t *testing.T) {
	t.Run("pgx defaults", func(t *testing.T) {
		ds, err := BuildDBCacheDataSource(DefaultDBCacheDriver, "db-user", "db-password", "db-host", "5432", "db-name", "")
		require.NoError(t, err)
		assert.Equal(t, "postgres://db-user:db-password@db-host:5432/db-name?sslmode=disable", ds)
	})

	t.Run("pgx with SSL and password", func(t *testing.T) {
		ds, err := BuildDBCacheDataSource("pgx", "db-user", "db-password", "db-host", "5432", "db-name", "verify-full")
		require.NoError(t, err)
		assert.Equal(t, "postgres://db-user:db-password@db-host:5432/db-name?sslmode=verify-full", ds)
	})

	t.Run("pgx with SSL without password", func(t *testing.T) {
		ds, err := BuildDBCacheDataSource("pgx", "db-user", "", "db-host", "5432", "db-name", "require")
		require.NoError(t, err)
		assert.Equal(t, "postgres://db-user@db-host:5432/db-name?sslmode=require", ds)
	})

	t.Run("pgx password with reserved URL characters", func(t *testing.T) {
		const password = "p@ss:w/rd#99%"
		ds, err := BuildDBCacheDataSource("pgx", "db-user", password, "db-host", "5432", "db-name", "require")
		require.NoError(t, err)

		parsed, err := url.Parse(ds)
		require.NoError(t, err)
		gotPassword, ok := parsed.User.Password()
		require.True(t, ok)
		assert.Equal(t, password, gotPassword)
		assert.Equal(t, "require", parsed.Query().Get("sslmode"))
	})

	t.Run("pgx disable ssl password with reserved URL characters", func(t *testing.T) {
		const password = "100%#broken"
		ds, err := BuildDBCacheDataSource("pgx", "porch", password, "127.0.0.1", "5432", "porch", "")
		require.NoError(t, err)

		parsed, err := url.Parse(ds)
		require.NoError(t, err)
		gotPassword, ok := parsed.User.Password()
		require.True(t, ok)
		assert.Equal(t, password, gotPassword)
		assert.Equal(t, "disable", parsed.Query().Get("sslmode"))
	})

	t.Run("unsupported driver", func(t *testing.T) {
		_, err := BuildDBCacheDataSource("sqlite", "u", "p", "h", "1", "n", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported DB driver")
	})
}