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
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDBCacheOptionsFromEnv(t *testing.T) {
	dbEnvVars := []string{
		"DB_DRIVER", "DB_HOST", "DB_PORT", "DB_NAME", "DB_USER", "DB_PASSWORD", "DB_SSL_MODE",
	}
	clearDBEnv := func() {
		for _, envVar := range dbEnvVars {
			os.Unsetenv(envVar)
		}
	}

	t.Run("pgx defaults", func(t *testing.T) {
		clearDBEnv()
		os.Setenv("DB_HOST", "db-host")
		os.Setenv("DB_PORT", "5432")
		os.Setenv("DB_NAME", "db-name")
		os.Setenv("DB_USER", "db-user")
		os.Setenv("DB_PASSWORD", "db-password")

		opts, err := DBCacheOptionsFromEnv()
		require.NoError(t, err)
		assert.Equal(t, DefaultDBCacheDriver, opts.Driver)
		assert.Equal(t, "postgres://db-user:db-password@db-host:5432/db-name?sslmode=disable", opts.DataSource)
	})

	t.Run("pgx with SSL and password", func(t *testing.T) {
		clearDBEnv()
		os.Setenv("DB_HOST", "db-host")
		os.Setenv("DB_PORT", "5432")
		os.Setenv("DB_NAME", "db-name")
		os.Setenv("DB_USER", "db-user")
		os.Setenv("DB_PASSWORD", "db-password")
		os.Setenv("DB_SSL_MODE", "verify-full")

		opts, err := DBCacheOptionsFromEnv()
		require.NoError(t, err)
		assert.Equal(t, "postgres://db-user:db-password@db-host:5432/db-name?sslmode=verify-full", opts.DataSource)
	})

	t.Run("pgx with SSL without password", func(t *testing.T) {
		clearDBEnv()
		os.Setenv("DB_HOST", "db-host")
		os.Setenv("DB_PORT", "5432")
		os.Setenv("DB_NAME", "db-name")
		os.Setenv("DB_USER", "db-user")
		os.Setenv("DB_SSL_MODE", "require")

		opts, err := DBCacheOptionsFromEnv()
		require.NoError(t, err)
		assert.Equal(t, "postgres://db-user@db-host:5432/db-name?sslmode=require", opts.DataSource)
	})

	t.Run("missing DB_PASSWORD without SSL", func(t *testing.T) {
		clearDBEnv()
		os.Setenv("DB_HOST", "db-host")
		os.Setenv("DB_PORT", "5432")
		os.Setenv("DB_NAME", "db-name")
		os.Setenv("DB_USER", "db-user")

		_, err := DBCacheOptionsFromEnv()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "DB_PASSWORD")
	})
}
