#! /bin/bash
set -e
# ---------------------------------------------------------------------
# -- Setting permissions. The "postgres" user should be the one
# --  that has the permissions like a user provided by AWS
# ---------------------------------------------------------------------
export PGDATABASE=postgres
export PGUSER=aws_superuser

export ADMIN_USERNAME=${DB_USERNAME:-postgres}
export ADMIN_PASSWORD=${DB_PASSWORD:-test1234}

psql -v ON_ERROR_STOP=1 -c "CREATE ROLE postgres WITH CREATEDB CREATEROLE REPLICATION;"
if [ "$ADMIN_USERNAME" = postgres ]; then
  psql -v ON_ERROR_STOP=1 -v admin_password="$ADMIN_PASSWORD" <<'SQL'
ALTER ROLE postgres WITH LOGIN PASSWORD :'admin_password';
SQL
else
  psql -v ON_ERROR_STOP=1 -v admin_username="$ADMIN_USERNAME" -v admin_password="$ADMIN_PASSWORD" <<'SQL'
CREATE ROLE :"admin_username" WITH LOGIN PASSWORD :'admin_password' CREATEDB CREATEROLE;
GRANT postgres TO :"admin_username";
SQL
fi
psql -v ON_ERROR_STOP=1 <<'SQL'
REVOKE ALL ON pg_database FROM public;
REVOKE ALL ON pg_authid FROM public;
ALTER ROLE aws_superuser WITH NOLOGIN;
SQL
