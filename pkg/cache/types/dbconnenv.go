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
	"net/url"
	"os"
	"strings"

	configtypes "github.com/kptdev/porch/config/types"
)

// DBCacheOptionsFromEnv builds DB cache connection options from standard Porch DB_* env vars.
func DBCacheOptionsFromEnv() (configtypes.DBCacheOptions, error) {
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
		return configtypes.DBCacheOptions{}, fmt.Errorf("missing required environment variables: %v", missing)
	}

	dataSource, err := BuildDBCacheDataSource(driver, user, password, host, port, name, sslMode)
	if err != nil {
		return configtypes.DBCacheOptions{}, err
	}

	return configtypes.DBCacheOptions{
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

// BuildDBCacheDataSource builds a driver-specific database connection string.
func BuildDBCacheDataSource(driver, user, password, host, port, name, sslMode string) (string, error) {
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
	if sslMode == "" {
		sslMode = "disable"
	}

	u := &url.URL{
		Scheme: "postgres",
		Host:   net.JoinHostPort(host, port),
		Path:   "/" + name,
	}
	query := url.Values{}
	query.Set("sslmode", sslMode)
	u.RawQuery = query.Encode()

	if password != "" {
		u.User = url.UserPassword(user, password)
	} else {
		u.User = url.User(user)
	}

	return u.String()
}
