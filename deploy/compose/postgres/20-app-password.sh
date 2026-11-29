#!/bin/sh
# Sets the password of the application role "lawang", which the bootstrap (10-bootstrap.sql)
# has just created without one. The Postgres image runs this once, when the volume is empty,
# after the bootstrap and before the server listens on TCP.
#
# The password comes from the compose secret lawang_db_password and never from a command line:
# psql reads the file itself with a backquoted \set, so the value is in no process's arguments,
# and the quoted heredoc below is the script psql reads, not a shell string with the value in it.
# :'pw' quotes the value as an SQL literal. The statement does reach the server as text, so a
# server started with log_statement=ddl or all would log it; this stack's server logs no
# statements. A statement that fails is logged with its text too (log_min_error_statement is
# "error" by default), so the session raises that threshold to panic first, and an ALTER ROLE that
# errors cannot write the password into the server log either. Interactively, use psql's "\password lawang" instead, which hashes the password on
# the client.
set -e

secret=/run/secrets/lawang_db_password
if [ ! -s "$secret" ]; then
	echo "20-app-password: $secret is missing or empty; run make compose-env, then remove the volume and start again" >&2
	exit 1
fi

psql -v ON_ERROR_STOP=1 --no-psqlrc --no-password \
	--username "$POSTGRES_USER" --dbname "$POSTGRES_DB" <<'SQL'
\set pw `cat /run/secrets/lawang_db_password`
SET log_min_error_statement = panic;
ALTER ROLE lawang PASSWORD :'pw';
SQL
