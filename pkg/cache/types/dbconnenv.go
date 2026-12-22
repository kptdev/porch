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
)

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
