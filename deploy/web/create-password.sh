#!/bin/sh
# Generate a dedicated random password without printing it or putting it in argv.
set -eu
umask 077
target=${1:?usage: create-password.sh /absolute/path/to/new.secret}
case "$target" in /*.secret) ;; *) echo 'expected absolute .secret path' >&2; exit 2;; esac
# noclobber prevents replacing an existing credential by accident.
set -C
openssl rand -base64 24 > "$target"
echo 'Password generated in the requested private file (not printed).'
