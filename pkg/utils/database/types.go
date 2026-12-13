/*
 * Copyright 2021 kloeckner.i GmbH
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 * http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package database

import "context"

const (
	ACCESS_TYPE_READONLY  = "readOnly"
	ACCESS_TYPE_READWRITE = "readWrite"
	ACCESS_TYPE_MAINUSER  = "main"
)

// Credentials contains credentials to connect database
type Credentials struct {
	Name             string
	Username         string
	Password         string
	TemplatedSecrets map[string]string
}

type DatabaseUser struct {
	Username string `yaml:"user"`
	Password string `yaml:"password"`
	// PasswordHash, when non-empty (ClickHouse only), makes the operator
	// identify the user via IDENTIFIED WITH sha256_hash BY '<hex>' instead of a
	// plaintext password — used to adopt an existing credential by its hash.
	PasswordHash    string
	AccessType      string
	ExtraPrivileges []string
	GrantToAdmin    bool
	// A workaround mostly for AWS RDS. Since we can't
	// grant a user that is a member of rds_iam role to
	// the admin, we need to make the grant after a
	// user is revoked from rds_iam, hence it should
	// happen while it's being deleted
	GrantToAdminOnDelete bool
	// The following fields are currently honored only by the ClickHouse
	// engine; they are zero/nil for other engines. Types are kept
	// package-local so this package does not depend on api/v1beta1.
	Quota    *Quota
	Settings map[string]string
	// HostRegexp restricts the user to client hosts matching this host
	// pattern. Empty means no restriction.
	HostRegexp string
	// ExtraGrants are extra privilege grants applied to the user beyond the
	// per-database grant (e.g. cluster-wide or system-table privileges).
	ExtraGrants []Grant
	// Schema (Postgres only) is a schema provisioned OWNED BY this user, with
	// the user's per-database search_path pointed at it. Empty = no-op.
	Schema string
	// SearchPath overrides the role search_path applied when Schema is set.
	// Empty defaults to [Schema, public]. Postgres only.
	SearchPath []string
}

// Grant is a privilege grant: GRANT <Privileges> ON <On> TO user.
type Grant struct {
	Privileges string
	On         string
}

// CrossDatabaseGrant lets an existing role receive the standard
// setUserPermission flow on databases other than its own. Mirrors
// v1beta1.CrossDatabaseGrant; kept package-local so this package does not
// depend on api/v1beta1.
type CrossDatabaseGrant struct {
	Username   string
	Databases  []string
	AccessType string
}

// Quota is a per-user resource quota. A limit of 0 is not enforced.
type Quota struct {
	IntervalSeconds         int64
	MaxQueries              int64
	MaxResultRows           int64
	MaxExecutionTimeSeconds int64
}

// DatabaseAddress contains host and port of a database instance
type DatabaseAddress struct {
	Host string
	Port uint16
}

// AdminCredentials contains admin username and password of database server
type AdminCredentials struct {
	Username string `yaml:"user"`
	Password string `yaml:"password"`
}

// Database is interface for CRUD operate of different types of databases
type Database interface {
	GetServerVersion(ctx context.Context, user *DatabaseUser) (string, error)
	CheckStatus(ctx context.Context, user *DatabaseUser) error
	GetCredentials(ctx context.Context, user *DatabaseUser) Credentials
	ParseAdminCredentials(ctx context.Context, data map[string][]byte) (*DatabaseUser, error)
	GetDatabaseAddress(ctx context.Context) DatabaseAddress
	QueryAsUser(ctx context.Context, query string, user *DatabaseUser) (string, error)
	ListDatabases(ctx context.Context, user *DatabaseUser) ([]string, error)
	ListUsers(ctx context.Context, user *DatabaseUser) ([]string, error)
	createDatabase(ctx context.Context, admin *DatabaseUser) error
	deleteDatabase(ctx context.Context, admin *DatabaseUser) error
	createOrUpdateUser(ctx context.Context, admin *DatabaseUser, user *DatabaseUser) error
	createUser(ctx context.Context, admin *DatabaseUser, user *DatabaseUser) error
	updateUser(ctx context.Context, admin *DatabaseUser, user *DatabaseUser) error
	deleteUser(ctx context.Context, admin *DatabaseUser, user *DatabaseUser) error
	setUserPermission(ctx context.Context, admin *DatabaseUser, user *DatabaseUser) error
	revokePermissions(ctx context.Context, admin *DatabaseUser, user *DatabaseUser) error
	execAsUser(ctx context.Context, query string, user *DatabaseUser) error
}
