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
	"fmt"
	"net"
	"os"
	"strings"
)

// DBCacheOptionsFromEnv builds DB cache connection options from standard Porch DB_* env vars.
func DBCacheOptionsFromEnv() (DBCacheOptions, error) {
	driver := os.Getenv("DB_DRIVER")
	if driver == "" {
		driver = DefaultDBCacheDriver
	}

	host := os.Getenv("DB_HOST")
	port := os.Getenv("DB_PORT")
	name := os.Getenv("DB_NAME")
	user := os.Getenv("DB_USER")
	password := os.Getenv("DB_PASSWORD")
	sslMode := strings.ToLower(os.Getenv("DB_SSL_MODE"))

	if missing := missingDBCacheEnvVars(host, port, name, user, password, sslMode); len(missing) > 0 {
		return DBCacheOptions{}, fmt.Errorf("missing required environment variables: %v", missing)
	}

	dataSource, err := dbCacheDataSource(driver, user, password, host, port, name, sslMode)
	if err != nil {
		return DBCacheOptions{}, err
	}

	return DBCacheOptions{
		Driver:     driver,
		DataSource: dataSource,
	}, nil
}

func missingDBCacheEnvVars(host, port, name, user, password, sslMode string) []string {
	missing := []string{}
	if host == "" {
		missing = append(missing, "DB_HOST")
	}
	if port == "" {
		missing = append(missing, "DB_PORT")
	}
	if name == "" {
		missing = append(missing, "DB_NAME")
	}
	if user == "" {
		missing = append(missing, "DB_USER")
	}
	if sslMode == "" || sslMode == "disable" {
		if password == "" {
			missing = append(missing, "DB_PASSWORD")
		}
	}
	return missing
}

func dbCacheDataSource(driver, user, password, host, port, name, sslMode string) (string, error) {
	switch driver {
	case "pgx":
		return pgxDBCacheDataSource(user, password, host, port, name, sslMode), nil
	case "mysql":
		return fmt.Sprintf("%s:%s@tcp(%s:%s)/%s", user, password, host, port, name), nil
	default:
		return "", fmt.Errorf("unsupported DB driver: %s", driver)
	}
}

func pgxDBCacheDataSource(user, password, host, port, name, sslMode string) string {
	addr := net.JoinHostPort(host, port)
	if sslMode == "" || sslMode == "disable" {
		return fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=disable", user, password, addr, name)
	}
	if password != "" {
		return fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=%s", user, password, addr, name, sslMode)
	}
	return fmt.Sprintf("postgres://%s@%s/%s?sslmode=%s", user, addr, name, sslMode)
}
