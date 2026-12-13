#! /bin/bash
set -e
# ---------------------------------------------------------------------
# -- Setting permissions. The "postgres" user should be the one
# --  that has the permissions like a user provided by Azure
# ---------------------------------------------------------------------
export PGDATABASE=postgres
export PGUSER=az_admin
export ADMIN_USERNAME=${DB_USERNAME:-postgres}
export ADMIN_PASSWORD=${DB_PASSWORD:-test1234}

psql -v ON_ERROR_STOP=1 -v admin_username="$ADMIN_USERNAME" -v admin_password="$ADMIN_PASSWORD" <<'SQL'
CREATE USER :"admin_username" WITH PASSWORD :'admin_password' CREATEDB CREATEROLE;
GRANT pg_monitor TO az_admin;
GRANT az_admin TO :"admin_username";
GRANT pg_read_all_settings TO :"admin_username";
GRANT pg_read_all_stats TO :"admin_username";
GRANT pg_stat_scan_tables TO :"admin_username";
SQL
# ---------------------------------------------------------------------
# -- Azure has a complicated extensions setup,
# --  so it doesn't make sense to test them here
# -- Only "uuid-ossd" is tested properly by marking it as a trusted
# ---------------------------------------------------------------------
export PGDATABASE=template1
psql -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pgcrypto;"
