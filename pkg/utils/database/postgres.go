/*
 * Copyright 2021 kloeckner.i GmbH
 * Copyright 2023 DB-Operator Authors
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

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	// Don't delete below package. Used for driver "cloudsqlpostgres"
	_ "github.com/GoogleCloudPlatform/cloudsql-proxy/proxy/dialers/postgres"
	"github.com/db-operator/db-operator/v2/pkg/utils/kci"
	"sigs.k8s.io/controller-runtime/pkg/log"

	// Don't delete below package. Used for driver "postgres"
	"github.com/lib/pq"
)

// Postgres is a database interface, abstracted object
// represents a database on postgres instance
// can be used to execute query to postgres database
type Postgres struct {
	Backend          string
	Host             string
	Port             uint16
	Database         string
	Monitoring       bool
	Extensions       []string
	SSLEnabled       bool
	SkipCAVerify     bool
	DropPublicSchema bool
	Schemas          []string
	Template         string
	// Owner, PostInitSQL and CrossDatabaseGrants are derived from
	// v1beta1.Postgres and applied at the end of createDatabase. See the
	// CRD field doc for semantics.
	Owner               string
	PostInitSQL         []string
	CrossDatabaseGrants []CrossDatabaseGrant
	// A user that is created with the Database
	//  it's required to set default privileges
	//  for additional users
	MainUser *DatabaseUser
	// A workaround for AWS RDS that should make it possible
	// to create users with RDS_IAM role without breaking
	// admin/main users by connection as an admin and then
	// setting role to the user that is being created
	RDSIAMImpersonateWorkaround bool
	// If true, databases with active connections will be
	// forcefully removed.
	ForceDelete bool
	// testExec and testUserExists stand in for the live server in unit tests.
	// Production leaves both nil.
	testExec       func(ctx context.Context, database, query string, admin *DatabaseUser) error
	testUserExists func(ctx context.Context, admin *DatabaseUser, user *DatabaseUser) (bool, error)
}

const postgresDefaultSSLMode = "disable"

// postgresQueryTimeout bounds every query issued by the operator. The libpq
// statement_timeout option is not honoured when the connection is proxied
// through pgpool, so the deadline is enforced client-side on the context:
// when it fires, lib/pq aborts the call and the reconcile worker is freed
// instead of hanging indefinitely on a blocked query.
const postgresQueryTimeout = 60 * time.Second

// Internal helpers, these functions are not part for the `Database` interface

func (p Postgres) sslMode() string {
	if !p.SSLEnabled {
		return "disable"
	}

	if p.SSLEnabled && !p.SkipCAVerify {
		return "verify-ca"
	}

	if p.SSLEnabled && p.SkipCAVerify {
		return "require"
	}

	return postgresDefaultSSLMode
}

func (p Postgres) getDbConn(dbname, user, password string) (*sql.DB, error) {
	var db *sql.DB
	var sqldriver string

	switch p.Backend {
	case "google":
		sqldriver = "cloudsqlpostgres"
	default:
		sqldriver = "postgres"
	}

	// connect_timeout bounds the TCP connect; statement_timeout bounds every
	// query. Without the latter a reconcile can still hang indefinitely on a
	// query that blocks on a lock held by the application (e.g. GRANT/REVOKE
	// or DROP against a busy database), starving the single worker. 60s is
	// well above any DDL the operator issues against an empty database.
	dataSourceName := fmt.Sprintf("host=%s port=%d dbname=%s user=%s password=%s sslmode=%s connect_timeout=10 options='-c statement_timeout=60000'", p.Host, p.Port, dbname, user, password, p.sslMode())
	db, err := sql.Open(sqldriver, dataSourceName)
	if err != nil {
		return nil, fmt.Errorf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	db.SetConnMaxLifetime(1 * time.Second)

	if err := db.Ping(); err != nil {
		db.Close()
		db = nil
		return nil, err
	}
	return db, err
}

func (p Postgres) executeExec(ctx context.Context, database, query string, admin *DatabaseUser) error {
	log := log.FromContext(ctx)
	ctx, cancel := context.WithTimeout(ctx, postgresQueryTimeout)
	defer cancel()
	db, err := p.getDbConn(database, admin.Username, admin.Password)
	if err != nil {
		log.Error(err, "failed to open a db connection")
		return err
	}

	defer db.Close()
	_, err = db.ExecContext(ctx, query)

	return err
}

func (p Postgres) exec(ctx context.Context, database, query string, admin *DatabaseUser) error {
	if p.testExec != nil {
		return p.testExec(ctx, database, query, admin)
	}
	return p.executeExec(ctx, database, query, admin)
}

func (p Postgres) userExists(ctx context.Context, admin *DatabaseUser, user *DatabaseUser) (bool, error) {
	if p.testUserExists != nil {
		return p.testUserExists(ctx, admin, user)
	}
	return p.isUserExist(ctx, admin, user)
}

func postgresDropOwnedStatement(username string, cascade bool) string {
	stmt := fmt.Sprintf("DROP OWNED BY \"%s\"", username)
	if cascade {
		stmt += " CASCADE"
	}
	return stmt + ";"
}

// postgresDependentObjectsStillExist reports PostgreSQL 2BP01
// (dependent_objects_still_exist). DROP OWNED BY without CASCADE and DROP USER
// both return it when other objects still depend on the role's objects.
func postgresDependentObjectsStillExist(err error) bool {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return pqErr.Code == "2BP01"
	}
	return false
}

// postgresInvalidSchemaName reports PostgreSQL 3F000 (invalid_schema_name).
func postgresInvalidSchemaName(err error) bool {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return pqErr.Code == "3F000"
	}
	return false
}

// grantOnSchema applies grantSQL. When that schema is absent, it creates the
// requested schema and retries the same grant once.
func (p Postgres) grantOnSchema(ctx context.Context, admin *DatabaseUser, schema, grantSQL string) error {
	err := p.exec(ctx, p.Database, grantSQL, admin)
	if err == nil {
		return nil
	}
	if postgresInvalidSchemaName(err) {
		createSchema := fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s;", pq.QuoteIdentifier(schema))
		if createErr := p.exec(ctx, p.Database, createSchema, admin); createErr != nil {
			return createErr
		}
		return p.exec(ctx, p.Database, grantSQL, admin)
	}
	return err
}

func (p Postgres) execAsUser(ctx context.Context, query string, user *DatabaseUser) error {
	log := log.FromContext(ctx)
	ctx, cancel := context.WithTimeout(ctx, postgresQueryTimeout)
	defer cancel()
	db, err := p.getDbConn(p.Database, user.Username, user.Password)
	if err != nil {
		log.Error(err, "failed to open a db connection")
		return err
	}

	defer db.Close()
	_, err = db.ExecContext(ctx, query)

	return err
}

func (p Postgres) execSettingRole(ctx context.Context, database, query string, user *DatabaseUser, admin *DatabaseUser) error {
	log := log.FromContext(ctx)
	ctx, cancel := context.WithTimeout(ctx, postgresQueryTimeout)
	defer cancel()
	setUserRole := fmt.Sprintf("SET ROLE \"%s\"", user.Username)
	db, err := p.getDbConn(database, admin.Username, admin.Password)
	if err != nil {
		log.Error(err, "failed to open a db connection")
		return err
	}
	defer db.Close()

	// Run both statements on one dedicated connection so SET ROLE stays in effect.
	conn, err := db.Conn(ctx)
	if err != nil {
		log.Error(err, "failed to acquire a dedicated db connection")
		return err
	}
	defer conn.Close()

	if _, err = conn.ExecContext(ctx, setUserRole); err != nil {
		log.Error(err, "failed to set role", "query", setUserRole)
		return err
	}
	if _, err = conn.ExecContext(ctx, query); err != nil {
		return err
	}

	return nil
}

func (p Postgres) isDbExist(ctx context.Context, admin *DatabaseUser) (bool, error) {
	check := fmt.Sprintf("SELECT 1 FROM pg_database WHERE datname = '%s';", p.Database)

	return p.isRowExist(ctx, "postgres", check, admin.Username, admin.Password)
}

func (p Postgres) isUserExist(ctx context.Context, admin *DatabaseUser, user *DatabaseUser) (bool, error) {
	check := fmt.Sprintf("SELECT 1 FROM pg_user WHERE usename = '%s';", user.Username)

	return p.isRowExist(ctx, "postgres", check, admin.Username, admin.Password)
}

func (p Postgres) isRowExist(ctx context.Context, database, query, user, password string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, postgresQueryTimeout)
	defer cancel()
	db, err := p.getDbConn(database, user, password)
	if err != nil {
		return false, err
	}
	defer db.Close()

	var name string
	err = db.QueryRowContext(ctx, query).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (p Postgres) dropPublicSchema(ctx context.Context, admin *DatabaseUser) error {
	log := log.FromContext(ctx)
	if p.Monitoring {
		return fmt.Errorf("can not drop public schema when monitoring is enabled on instance level")
	}

	drop := "DROP SCHEMA IF EXISTS public;"
	if err := p.executeExec(ctx, p.Database, drop, admin); err != nil {
		log.Error(err, "failed to drop the schema Public")
		return err
	}
	return nil
}

func (p Postgres) createSchemas(ctx context.Context, actor *DatabaseUser) error {
	log := log.FromContext(ctx)
	for _, schema := range p.Schemas {
		createSchema := fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s;", pq.QuoteIdentifier(schema))
		if err := p.executeExec(ctx, p.Database, createSchema, actor); err != nil {
			log.Error(err, "failed to create schema", "schema", schema)
			return err
		}
	}

	return nil
}

func (p Postgres) checkSchemas(ctx context.Context, user *DatabaseUser) error {
	if p.DropPublicSchema {
		query := "SELECT 1 FROM pg_cataLog.pg_namespace WHERE nspname = 'public';"
		exists, err := p.isRowExist(ctx, p.Database, query, user.Username, user.Password)
		if err != nil {
			return err
		}
		if exists {
			return fmt.Errorf("schema public still exists")
		}
	}
	for _, s := range p.Schemas {
		query := fmt.Sprintf("SELECT 1 FROM pg_cataLog.pg_namespace WHERE nspname = %s;", pq.QuoteLiteral(s))
		exists, err := p.isRowExist(ctx, p.Database, query, user.Username, user.Password)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("couldn't find schema %s in database %s", s, p.Database)
		}
	}
	return nil
}

func (p Postgres) addExtensions(ctx context.Context, admin *DatabaseUser) error {
	for _, ext := range p.Extensions {
		query := fmt.Sprintf("CREATE EXTENSION IF NOT EXISTS %s;", pq.QuoteIdentifier(ext))
		err := p.executeExec(ctx, p.Database, query, admin)
		if err != nil {
			return err
		}
	}
	return nil
}

func (p Postgres) enableMonitoring(ctx context.Context, admin *DatabaseUser) error {
	monitoringExtension := "pg_stat_statements"

	query := fmt.Sprintf("CREATE EXTENSION IF NOT EXISTS %s;", pq.QuoteIdentifier(monitoringExtension))
	err := p.executeExec(ctx, p.Database, query, admin)
	if err != nil {
		return err
	}

	return nil
}

func (p Postgres) checkExtensions(ctx context.Context, user *DatabaseUser) error {
	for _, ext := range p.Extensions {
		query := fmt.Sprintf("SELECT 1 FROM pg_extension WHERE extname = %s;", pq.QuoteLiteral(ext))
		exists, err := p.isRowExist(ctx, p.Database, query, user.Username, user.Password)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("couldn't find extension %s in database %s", ext, p.Database)
		}
	}

	return nil
}

// Functions that implement the `Database` interface

// CheckStatus checks status of postgres database
// if the connection to database works
func (p Postgres) CheckStatus(ctx context.Context, user *DatabaseUser) error {
	ctx, cancel := context.WithTimeout(ctx, postgresQueryTimeout)
	defer cancel()
	db, err := p.getDbConn(p.Database, user.Username, user.Password)
	if err != nil {
		return fmt.Errorf("db conn test failed - couldn't get db conn: %s", err)
	}
	defer db.Close()
	res, err := db.QueryContext(ctx, "SELECT 1")
	if err != nil {
		return fmt.Errorf("db conn test failed - failed to execute query: %s", err)
	}
	res.Close()

	if err := p.checkSchemas(ctx, user); err != nil {
		return err
	}

	if err := p.checkExtensions(ctx, user); err != nil {
		return err
	}

	return nil
}

// GetCredentials returns credentials of the postgres database
func (p Postgres) GetCredentials(ctx context.Context, user *DatabaseUser) Credentials {
	return Credentials{
		Name:     p.Database,
		Username: user.Username,
		Password: user.Password,
	}
}

// ParseAdminCredentials parse admin username and password of postgres database from secret data
// If "user" key is not defined, take "postgres" as admin user by default
func (p Postgres) ParseAdminCredentials(ctx context.Context, data map[string][]byte) (*DatabaseUser, error) {
	admin := &DatabaseUser{}

	_, ok := data["user"]
	if ok {
		admin.Username = string(data["user"])
	} else {
		// default admin username is "postgres"
		admin.Username = "postgres"
	}

	// if "password" key is defined in data, take value as password
	_, ok = data["password"]
	if ok {
		admin.Password = string(data["password"])
		return admin, nil
	}

	// take value of "postgresql-password" key as password if "password" key is not defined in data
	// it's compatible with secret created by stable postgres chart
	_, ok = data["postgresql-password"]
	if ok {
		admin.Password = string(data["postgresql-password"])
		return admin, nil
	}

	// take value of "postgresql-password" key as password if "postgresql-password" and "password" key is not defined in data
	// it's compatible with secret created by stable postgres chart
	_, ok = data["postgresql-postgres-password"]
	if ok {
		admin.Password = string(data["postgresql-postgres-password"])
		return admin, nil
	}

	return admin, errors.New("can not find postgres admin credentials")
}

func (p Postgres) GetDatabaseAddress(ctx context.Context) DatabaseAddress {
	return DatabaseAddress{
		Host: p.Host,
		Port: p.Port,
	}
}

func (p Postgres) QueryAsUser(ctx context.Context, query string, user *DatabaseUser) (string, error) {
	log := log.FromContext(ctx)
	ctx, cancel := context.WithTimeout(ctx, postgresQueryTimeout)
	defer cancel()
	db, err := p.getDbConn(p.Database, user.Username, user.Password)
	if err != nil {
		log.Error(err, "failed to open a db connection")
		return "", err
	}
	defer db.Close()

	var result string
	if err := db.QueryRowContext(ctx, query).Scan(&result); err != nil {
		log.Error(err, "failed executing query", "query", query)
		return "", err
	}
	return result, nil
}

func (p Postgres) createDatabase(ctx context.Context, admin *DatabaseUser) error {
	log := log.FromContext(ctx)
	var create string
	if len(p.Template) > 0 {
		log.Info("Creating database from template", "database", p.Database, "template", p.Template)
		create = fmt.Sprintf("CREATE DATABASE \"%s\" TEMPLATE \"%s\";", p.Database, p.Template)
	} else {
		create = fmt.Sprintf("CREATE DATABASE \"%s\";", p.Database)
	}

	exists, err := p.isDbExist(ctx, admin)
	if err != nil {
		log.Error(err, "failed checking postgres database existence")
		return err
	}
	if !exists {
		err := p.executeExec(ctx, "postgres", create, admin)
		if err != nil {
			// 42P04 = duplicate_database. another reconcile or process can create the
			// database between the isDbExist check and this CREATE. The DB existing IS the desired
			// state — treat duplicate_database as idempotent success instead of wedging the
			// Database CR at status=false forever.
			if pqErr, ok := err.(*pq.Error); ok && pqErr.Code == "42P04" {
				log.Info("database already exists; treating CREATE as idempotent success", "database", p.Database)
			} else {
				log.Error(err, "failed creating postgres database")
				return err
			}
		}
	}

	if p.Monitoring {
		err := p.enableMonitoring(ctx, admin)
		if err != nil {
			return fmt.Errorf("can not enable monitoring - %s", err)
		}
	}

	err = p.addExtensions(ctx, admin)
	if err != nil {
		return fmt.Errorf("can not add extension - %s", err)
	}

	if p.DropPublicSchema {
		if err := p.dropPublicSchema(ctx, admin); err != nil {
			return fmt.Errorf("can not drop public schema - %s", err)
		}
		if len(p.Schemas) == 0 {
			log.Info("the public schema is dropped, but no additional schemas are created, schema creation must be handled on the application side now")
		}
	}

	if len(p.Schemas) > 0 {
		if err := p.createSchemas(ctx, admin); err != nil {
			log.Error(err, "failed creating additional schemas")
			return err
		}
	}

	if err := p.alterDatabaseOwner(ctx, admin); err != nil {
		return fmt.Errorf("can not alter database owner - %s", err)
	}

	if err := p.executePostInitSQL(ctx, admin); err != nil {
		return fmt.Errorf("can not execute postInitSQL - %s", err)
	}

	if err := p.applyCrossDatabaseGrants(ctx, admin); err != nil {
		return fmt.Errorf("can not apply cross-database grants - %s", err)
	}

	return nil
}

// alterDatabaseOwner transfers ownership of the database (and the public
// schema) to p.Owner. No-op when Owner is empty. The public-schema reassign
// is what unblocks PG15+ applications whose user is not the database owner
// and would otherwise hit "permission denied for schema public" on CREATE.
func (p Postgres) alterDatabaseOwner(ctx context.Context, admin *DatabaseUser) error {
	if p.Owner == "" {
		return nil
	}
	log := log.FromContext(ctx)
	alterDB := fmt.Sprintf(
		"ALTER DATABASE %s OWNER TO %s;",
		pq.QuoteIdentifier(p.Database),
		pq.QuoteIdentifier(p.Owner),
	)
	if err := p.executeExec(ctx, "postgres", alterDB, admin); err != nil {
		log.Error(err, "failed ALTER DATABASE OWNER", "database", p.Database, "owner", p.Owner)
		return err
	}
	alterSchema := fmt.Sprintf(
		"ALTER SCHEMA %s OWNER TO %s;",
		pq.QuoteIdentifier("public"),
		pq.QuoteIdentifier(p.Owner),
	)
	if err := p.executeExec(ctx, p.Database, alterSchema, admin); err != nil {
		log.Error(err, "failed ALTER SCHEMA public OWNER", "database", p.Database, "owner", p.Owner)
		return err
	}
	return nil
}

// executePostInitSQL runs each declared PostInitSQL statement as the admin
// against p.Database. Statements are intended to be idempotent.
func (p Postgres) executePostInitSQL(ctx context.Context, admin *DatabaseUser) error {
	log := log.FromContext(ctx)
	for i, stmt := range p.PostInitSQL {
		if err := p.executeExec(ctx, p.Database, stmt, admin); err != nil {
			log.Error(err, "failed executing postInitSQL statement", "index", i, "database", p.Database)
			return err
		}
	}
	return nil
}

// applyCrossDatabaseGrants iterates declared cross-database grants and
// applies the existing setUserPermission flow on each target database by
// targeting a copy of the receiver at the sibling database. Grants are
// scoped to the public schema of the target.
func (p Postgres) applyCrossDatabaseGrants(ctx context.Context, admin *DatabaseUser) error {
	log := log.FromContext(ctx)
	for _, grant := range p.CrossDatabaseGrants {
		for _, targetDB := range grant.Databases {
			sub := p
			sub.Database = targetDB
			sub.Schemas = nil
			sub.DropPublicSchema = false
			user := &DatabaseUser{
				Username:   grant.Username,
				AccessType: grant.AccessType,
			}
			if err := sub.setUserPermission(ctx, admin, user); err != nil {
				log.Error(
					err, "failed applying cross-database grant",
					"username", grant.Username,
					"targetDB", targetDB,
					"accessType", grant.AccessType,
				)
				return err
			}
		}
	}
	return nil
}

func (p Postgres) deleteDatabase(ctx context.Context, admin *DatabaseUser) error {
	log := log.FromContext(ctx)
	revoke := fmt.Sprintf("REVOKE CONNECT ON DATABASE \"%s\" FROM PUBLIC, \"%s\";", p.Database, admin.Username)
	delete := fmt.Sprintf("DROP DATABASE \"%s\"", p.Database)

	if p.ForceDelete {
		delete = fmt.Sprintf("%s WITH (FORCE)", delete)
	}

	exists, err := p.isDbExist(ctx, admin)
	if err != nil {
		log.Error(err, "failed checking postgres database existence")
		return err
	}
	if exists {
		err := p.executeExec(ctx, "postgres", revoke, admin)
		if err != nil {
			// 3D000 = invalid_catalog_name. The DB can be dropped by another
			// process (or a prior interrupted reconcile) between isDbExist and
			// REVOKE. The desired state is "DB does not exist" — treat as success.
			pqErr, ok := err.(*pq.Error)
			if ok && pqErr.Code == "3D000" {
				log.Info("database already dropped during revoke, treating as idempotent success", "database", p.Database)
				return nil
			}
			log.Error(err, "failed revoking connection on database", "connection", revoke)
			return err
		}

		err = kci.Retry(3, 5*time.Second, func() error {
			err := p.executeExec(ctx, "postgres", delete, admin)
			if err != nil {
				// This error will result in a retry
				log.V(2).Info("failed with error, retrying", "error", err)
				return err
			}

			return nil
		})
		if err != nil {
			log.V(2).Info("failed with error, retrying", "error", err)
			return err
		}
	}
	return nil
}

func (p Postgres) createOrUpdateUser(ctx context.Context, admin *DatabaseUser, user *DatabaseUser) error {
	log := log.FromContext(ctx)
	exists, err := p.isUserExist(ctx, admin, user)
	if err != nil {
		log.Error(err, "failed checking postgres user existence")
		return err
	}
	if !exists {
		if err := p.createUser(ctx, admin, user); err != nil {
			log.Error(err, "failed creating postgres user")
			return err
		}
	} else {
		if err := p.updateUser(ctx, admin, user); err != nil {
			log.Error(err, "failed updating postgres user")
			return err
		}
	}

	if err := p.setUserPermission(ctx, admin, user); err != nil {
		return err
	}
	return nil
}

func (p Postgres) createUser(ctx context.Context, admin *DatabaseUser, user *DatabaseUser) error {
	log := log.FromContext(ctx)

	exists, err := p.isUserExist(ctx, admin, user)
	if err != nil {
		log.Error(err, "failed checking postgres user existence")
		return err
	}
	if exists {
		log.Info("postgres user already exists, updating", "user", user.Username)
		return p.updateUser(ctx, admin, user)
	}

	create := fmt.Sprintf("CREATE USER \"%s\" WITH ENCRYPTED PASSWORD '%s' NOSUPERUSER;", user.Username, user.Password)
	if err := p.executeExec(ctx, "postgres", create, admin); err != nil {
		log.Error(err, "failed creating postgres user")
		return err
	}

	if err := p.setUserPermission(ctx, admin, user); err != nil {
		return err
	}

	return nil
}

func (p Postgres) updateUser(ctx context.Context, admin *DatabaseUser, user *DatabaseUser) error {
	log := log.FromContext(ctx)
	update := fmt.Sprintf("ALTER ROLE \"%s\" WITH ENCRYPTED PASSWORD '%s';", user.Username, user.Password)

	exists, err := p.isUserExist(ctx, admin, user)
	if err != nil {
		log.Error(err, "failed checking postgres user existence")
		return err
	}
	if !exists {
		err := fmt.Errorf("user doesn't exist yet: %s", user.Username)
		return err
	} else {
		err := p.executeExec(ctx, "postgres", update, admin)
		if err != nil {
			log.Error(err, "failed updating postgres user", "query", update)
			return err
		}
	}

	if err := p.setUserPermission(ctx, admin, user); err != nil {
		return err
	}
	return nil
}

func (p Postgres) setUserPermission(ctx context.Context, admin *DatabaseUser, user *DatabaseUser) error {
	log := log.FromContext(ctx)
	schemas := p.Schemas
	if !p.DropPublicSchema {
		schemas = append(schemas, "public")
	}

	if p.RDSIAMImpersonateWorkaround {
		log.Info("An experimental feature is enabled: RDS IAM workaround")
	}

	var actingUser *DatabaseUser

	// Grant user role to the admin user. It's required to make generic instances work with Azure.
	if user.GrantToAdmin {
		actingUser = admin
		assignRoleToAdmin := fmt.Sprintf("GRANT \"%s\" TO \"%s\";", user.Username, admin.Username)
		if err := p.executeExec(ctx, p.Database, assignRoleToAdmin, admin); err != nil {
			log.Error(err, "failed granting user to admin", "username", user.Username, "admin", admin.Username)
		}
	} else {
		actingUser = user
	}

	switch user.AccessType {
	case ACCESS_TYPE_MAINUSER:
		grant := fmt.Sprintf("GRANT ALL PRIVILEGES ON DATABASE \"%s\" TO \"%s\";", p.Database, user.Username)
		err := p.exec(ctx, "postgres", grant, admin)
		if err != nil {
			log.Error(err, "failed granting all privileges to user", "query", grant)
			return err
		}
		grantCreateToAdmin := fmt.Sprintf("GRANT CREATE ON DATABASE \"%s\" to \"%s\";", p.Database, admin.Username)
		if err := p.exec(ctx, p.Database, grantCreateToAdmin, admin); err != nil {
			log.Error(err, "failed to grant usage access on database", "username", user.Username, "database", p.Database)
			return err
		}

		for _, s := range schemas {
			grantUserAccess := fmt.Sprintf("GRANT ALL ON SCHEMA \"%s\" TO \"%s\"", s, user.Username)
			if err := p.grantOnSchema(ctx, admin, s, grantUserAccess); err != nil {
				log.Error(err, "failed to grant usage access on schema", "username", user.Username, "schema", s)
				return err
			}
		}
	case ACCESS_TYPE_READWRITE:
		for _, s := range schemas {
			grantUsage := fmt.Sprintf("GRANT USAGE ON SCHEMA \"%s\" TO \"%s\"", s, user.Username)
			grantTables := fmt.Sprintf("GRANT SELECT, INSERT, DELETE, UPDATE, TRUNCATE ON ALL TABLES IN SCHEMA \"%s\" TO \"%s\"", s, user.Username)
			defaultPrivileges := fmt.Sprintf(
				"ALTER DEFAULT PRIVILEGES FOR ROLE \"%s\" IN SCHEMA \"%s\" GRANT SELECT, INSERT, DELETE, UPDATE, TRUNCATE ON TABLES TO \"%s\";",
				p.MainUser.Username,
				s,
				user.Username,
			)
			grantSequences := fmt.Sprintf("GRANT UPDATE, USAGE, SELECT ON ALL SEQUENCES IN SCHEMA \"%s\" TO \"%s\"", s, user.Username)
			defaultPrivilegesSeq := fmt.Sprintf(
				"ALTER DEFAULT PRIVILEGES FOR ROLE \"%s\" IN SCHEMA \"%s\" GRANT UPDATE, USAGE, SELECT ON SEQUENCES TO \"%s\";",
				p.MainUser.Username,
				s,
				user.Username,
			)

			err := p.executeExec(ctx, p.Database, grantUsage, admin)
			if err != nil {
				log.Error(err, "failed updating postgres user", "query", grantUsage)
				return err
			}
			err = p.executeExec(ctx, p.Database, grantTables, admin)
			if err != nil {
				log.Error(err, "failed updating postgres user", "query", grantTables)
				return err
			}
			err = p.executeExec(ctx, p.Database, grantSequences, admin)
			if err != nil {
				log.Error(err, "failed updating postgres user", "query", grantSequences)
				return err
			}
			// If user is granted to the admin, admin can alter default privileges
			// on installations that are not providing superusers
			if p.RDSIAMImpersonateWorkaround {
				err = p.execSettingRole(ctx, p.Database, defaultPrivileges, actingUser, admin)
				if err != nil {
					log.Error(err, "failed updating postgres user", "query", defaultPrivileges)
					return err
				}
				err = p.execSettingRole(ctx, p.Database, defaultPrivilegesSeq, actingUser, admin)
				if err != nil {
					log.Error(err, "failed updating postgres user", "query", defaultPrivilegesSeq)
					return err
				}
			} else {
				err = p.executeExec(ctx, p.Database, defaultPrivileges, admin)
				if err != nil {
					log.Error(err, "failed updating postgres user", "query", defaultPrivileges)
					return err
				}
				err = p.executeExec(ctx, p.Database, defaultPrivilegesSeq, admin)
				if err != nil {
					log.Error(err, "failed updating postgres user", "query", defaultPrivilegesSeq)
					return err
				}
			}
		}
	case ACCESS_TYPE_READONLY:
		for _, s := range schemas {
			grantUsage := fmt.Sprintf("GRANT USAGE ON SCHEMA \"%s\" TO \"%s\"", s, user.Username)
			grantTables := fmt.Sprintf("GRANT SELECT ON ALL TABLES IN SCHEMA \"%s\" TO \"%s\"", s, user.Username)
			defaultPrivileges := fmt.Sprintf(
				"ALTER DEFAULT PRIVILEGES FOR ROLE \"%s\" IN SCHEMA \"%s\" GRANT SELECT ON TABLES TO \"%s\";",
				p.MainUser.Username,
				s,
				user.Username,
			)
			grantSequences := fmt.Sprintf("GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA \"%s\" TO \"%s\"", s, user.Username)
			defaultPrivilegesSeq := fmt.Sprintf(
				"ALTER DEFAULT PRIVILEGES FOR ROLE \"%s\" IN SCHEMA \"%s\" GRANT USAGE, SELECT ON SEQUENCES TO \"%s\";",
				p.MainUser.Username,
				s,
				user.Username,
			)
			err := p.executeExec(ctx, p.Database, grantUsage, admin)
			if err != nil {
				log.Error(err, "failed updating postgres user", "query", grantUsage)
				return err
			}
			err = p.executeExec(ctx, p.Database, grantTables, admin)
			if err != nil {
				log.Error(err, "failed updating postgres user", "query", grantTables)
				return err
			}
			err = p.executeExec(ctx, p.Database, grantSequences, admin)
			if err != nil {
				log.Error(err, "failed updating postgres user", "query", grantTables)
				return err
			}
			if p.RDSIAMImpersonateWorkaround {
				err = p.execSettingRole(ctx, p.Database, defaultPrivileges, actingUser, admin)
				if err != nil {
					log.Error(err, "failed updating postgres user", "query", defaultPrivileges)
					return err
				}
				err = p.execSettingRole(ctx, p.Database, defaultPrivilegesSeq, actingUser, admin)
				if err != nil {
					log.Error(err, "failed updating postgres user", "query", defaultPrivilegesSeq)
					return err
				}
			} else {
				err = p.executeExec(ctx, p.Database, defaultPrivileges, admin)
				if err != nil {
					log.Error(err, "failed updating postgres user", "query", defaultPrivileges)
					return err
				}
				err = p.executeExec(ctx, p.Database, defaultPrivilegesSeq, admin)
				if err != nil {
					log.Error(err, "failed updating postgres user", "query", defaultPrivilegesSeq)
					return err
				}
			}
		}
	default:
		err := fmt.Errorf("unknown access type: %s", user.AccessType)
		return err
	}

	for _, role := range user.ExtraPrivileges {
		grantRole := fmt.Sprintf("GRANT \"%s\" to \"%s\"", role, user.Username)
		if err := p.executeExec(ctx, "postgres", grantRole, admin); err != nil {
			return err
		}
	}

	if err := p.ensureUserSchema(ctx, admin, user); err != nil {
		return err
	}

	return nil
}

// ensureUserSchema provisions, idempotently, a schema OWNED BY the user and
// points the user's per-database search_path at it. No-op when user.Schema is
// empty. Runs as the instance admin (a superuser, or a role that is a member of
// the user role), so it can assign ownership and alter the role's search_path.
// This is what lets multiple per-app consumers share one database, each owning
// its own schema, without bootstrap DDL in migration Jobs (ADR-111).
func (p Postgres) ensureUserSchema(ctx context.Context, admin *DatabaseUser, user *DatabaseUser) error {
	if user.Schema == "" {
		return nil
	}
	log := log.FromContext(ctx)

	searchPath := user.SearchPath
	if len(searchPath) == 0 {
		searchPath = []string{user.Schema, "public"}
	}
	quoted := make([]string, 0, len(searchPath))
	for _, s := range searchPath {
		quoted = append(quoted, pq.QuoteIdentifier(s))
	}

	// CREATE handles the fresh case (schema owned by the user from the start);
	// ALTER OWNER converges a schema that already exists under a different owner
	// (e.g. created by a legacy migration Job). Both are idempotent.
	stmts := []string{
		fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s AUTHORIZATION %s;",
			pq.QuoteIdentifier(user.Schema), pq.QuoteIdentifier(user.Username)),
		fmt.Sprintf("ALTER SCHEMA %s OWNER TO %s;",
			pq.QuoteIdentifier(user.Schema), pq.QuoteIdentifier(user.Username)),
		fmt.Sprintf("ALTER ROLE %s IN DATABASE %s SET search_path TO %s;",
			pq.QuoteIdentifier(user.Username), pq.QuoteIdentifier(p.Database), strings.Join(quoted, ", ")),
	}
	for _, stmt := range stmts {
		if err := p.executeExec(ctx, p.Database, stmt, admin); err != nil {
			log.Error(err, "failed ensuring user-owned schema",
				"schema", user.Schema, "user", user.Username, "query", stmt)
			return err
		}
	}
	return nil
}

func (p Postgres) revokePermissions(ctx context.Context, admin *DatabaseUser, user *DatabaseUser) error {
	log := log.FromContext(ctx)
	exists := false
	if user.AccessType != ACCESS_TYPE_MAINUSER {
		var err error
		exists, err = p.userExists(ctx, admin, user)
		if err != nil {
			log.Error(err, "failed checking postgres user existence")
			return err
		}
	}
	if exists {
		schemas := p.Schemas
		if !p.DropPublicSchema {
			schemas = append(schemas, "public")
		}

		// Remove all extra roles
		for _, role := range user.ExtraPrivileges {
			grantRole := fmt.Sprintf("REVOKE \"%s\" from \"%s\"", role, user.Username)
			if err := p.exec(ctx, "postgres", grantRole, admin); err != nil {
				return err
			}
		}
		if !user.GrantToAdmin && user.GrantToAdminOnDelete {
			log.Info("Granting user to admin", "user", user.Username)
			assignRoleToAdmin := fmt.Sprintf("GRANT \"%s\" TO \"%s\";", user.Username, admin.Username)
			if err := p.exec(ctx, p.Database, assignRoleToAdmin, admin); err != nil {
				log.Error(err, "failed granting user to admin", "username", user.Username, "admin", admin.Username)
			}
		}

		for _, schema := range schemas {
			revokeDefaults := fmt.Sprintf(
				"ALTER DEFAULT PRIVILEGES FOR ROLE \"%s\" IN SCHEMA \"%s\" REVOKE ALL ON TABLES FROM \"%s\";",
				p.MainUser.Username,
				schema,
				user.Username,
			)
			if err := p.exec(ctx, p.Database, revokeDefaults, admin); err != nil {
				log.Error(err, "failed removing default privileges from schema", "username", user.Username, "schema", schema)
				return err
			}
			revokeAll := fmt.Sprintf("REVOKE ALL ON SCHEMA \"%s\" FROM \"%s\";", schema, user.Username)
			if err := p.exec(ctx, p.Database, revokeAll, admin); err != nil {
				log.Error(err, "failed revoking privileges from schema", "username", user.Username, "schema", schema)
				return err
			}
			// CASCADE is intentionally absent. Permission revoke, including
			// extra-grant removal on a live database, must refuse when other
			// objects depend on this role. The delete path resolves that
			// refusal in deleteUser.
			dropOwned := postgresDropOwnedStatement(user.Username, false)
			if err := p.exec(ctx, p.Database, dropOwned, admin); err != nil {
				log.Error(err, "failed dropping owned", "username", user.Username)
				return err
			}
		}
	}
	return nil
}

func (p Postgres) deleteUser(ctx context.Context, admin *DatabaseUser, user *DatabaseUser) error {
	log := log.FromContext(ctx)
	exists, err := p.userExists(ctx, admin, user)
	if err != nil {
		log.Error(err, "failed checking postgres user existence")
		return err
	}
	if !exists {
		return nil
	}
	dropUser := fmt.Sprintf("DROP USER \"%s\";", user.Username)
	err = p.exec(ctx, "postgres", dropUser, admin)
	if err == nil {
		return nil
	}
	// A non-pq error (context deadline, connection failure) must propagate.
	// 2BP01 means dependents that DROP OWNED BY without CASCADE refused are
	// still blocking DROP USER. Drop those dependents, then retry once.
	if !postgresDependentObjectsStillExist(err) {
		return err
	}
	log.Error(err, "dependent objects still exist")
	if err := p.exec(ctx, p.Database, postgresDropOwnedStatement(user.Username, true), admin); err != nil {
		return err
	}
	return p.exec(ctx, "postgres", dropUser, admin)
}

// GetServerVersion implements [Database].
func (p Postgres) GetServerVersion(ctx context.Context, user *DatabaseUser) (string, error) {
	localCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	db, err := p.getDbConn(p.Database, user.Username, user.Password)
	if err != nil {
		return "", err
	}
	defer db.Close()
	var version string
	err = db.QueryRowContext(localCtx, "SHOW server_version;").Scan(&version)
	if err != nil {
		return "", err
	}
	return version, nil
}

// ListDatabases implements [Database].
func (p Postgres) ListDatabases(ctx context.Context, user *DatabaseUser) ([]string, error) {
	db, err := p.getDbConn(p.Database, user.Username, user.Password)
	if err != nil {
		return nil, err
	}

	defer db.Close()
	rows, err := db.Query(`
		SELECT datname
		FROM pg_database
		ORDER BY datname;
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var databases []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		databases = append(databases, name)
	}

	return databases, rows.Err()
}

// ListUsers implements [Database].
func (p Postgres) ListUsers(ctx context.Context, user *DatabaseUser) ([]string, error) {
	db, err := p.getDbConn(p.Database, user.Username, user.Password)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`
		SELECT rolname
		FROM pg_roles
		ORDER BY rolname;
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		users = append(users, name)
	}

	return users, rows.Err()
}
