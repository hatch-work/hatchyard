#!/bin/sh
# staging-check.sh: checks that the staging console (and, when given one, a
# server's gateway) answer the way a release should, before production gets
# it. There is no always-on staging server: without STAGING_GATEWAY_URL the
# script checks the console only and says the gateway checks were skipped.
# The production console's test runs cover a new release's servers.
#
# Settings (environment variables; no addresses live in this repository):
#   STAGING_CONSOLE_URL        the staging console, such as https://console.example.com
#   STAGING_GATEWAY_URL        optional: a server's gateway, such as https://yard.example.com.
#                              Without it the gateway checks are skipped.
#   STAGING_OPERATOR_KEY_FILE  optional, with STAGING_GATEWAY_URL: a file holding
#                              that server's operator key. With it, the script
#                              also asks the gateway which release it runs.
#   STAGING_EXPECTED_VERSION   the release the server should run, such as
#                              v1.2.3. Needed with STAGING_OPERATOR_KEY_FILE.
#
# It prints one line per check and exits 1 if any check failed.

set -u

failed=0
ok() { printf 'ok    %s\n' "$1"; }
bad() { printf 'FAIL  %s\n' "$1"; failed=1; }

need() {
	eval "v=\${$1:-}"
	if [ -z "$v" ]; then
		printf 'Set %s first: %s\n' "$1" "$2" >&2
		exit 2
	fi
}

need STAGING_CONSOLE_URL "the staging console's https address"
if ! command -v curl >/dev/null 2>&1; then
	echo "This script needs curl. Install it and run it again." >&2
	exit 2
fi

console=${STAGING_CONSOLE_URL%/}
gateway=${STAGING_GATEWAY_URL:-}
gateway=${gateway%/}

tmp=$(mktemp -d) || exit 2
trap 'rm -rf "$tmp"' EXIT INT TERM
body=$tmp/body

# fetch URL [curl options...]: saves the body in $body and prints the status
# code (000 when there was no answer at all).
fetch() {
	url=$1
	shift
	curl -sS -o "$body" -w '%{http_code}' --max-time 20 "$@" "$url" 2>"$tmp/err" || true
}

# expect NAME WANT GOT: one line for a status check.
expect() {
	if [ "$3" = "$2" ]; then
		ok "$1 answers $2"
	elif [ "$3" = "000" ]; then
		bad "$1 did not answer ($(head -c 200 "$tmp/err"))"
	else
		bad "$1 answered $3, expected $2"
	fi
}

# The console.
code=$(fetch "$console/healthz")
expect "console /healthz" 200 "$code"

code=$(fetch "$console/.well-known/openid-configuration")
expect "console OpenID discovery" 200 "$code"
if [ "$code" = 200 ]; then
	if grep -q '"hatchyard:needs"' "$body"; then
		ok "console OpenID discovery lists the hatchyard:needs scope"
	else
		bad "console OpenID discovery does not list the hatchyard:needs scope"
	fi
	if grep -q 'urn:ietf:params:oauth:grant-type:token-exchange' "$body"; then
		ok "console OpenID discovery lists token exchange"
	else
		bad "console OpenID discovery does not list token exchange (urn:ietf:params:oauth:grant-type:token-exchange)"
	fi
fi

code=$(fetch "$console/.well-known/oauth-authorization-server")
expect "console OAuth server metadata" 200 "$code"

code=$(fetch "$console/api/needs")
expect "console /api/needs without sign-in" 401 "$code"

# The gateway, when there is one to check.
if [ -z "$gateway" ]; then
	printf 'skip  gateway checks skipped (set STAGING_GATEWAY_URL to check a server)\n'
else
	code=$(fetch "$gateway/healthz")
	expect "gateway /healthz" 200 "$code"

	code=$(fetch "$gateway/.well-known/oauth-protected-resource")
	if [ "$code" = 200 ]; then
		if grep -q "\"$console\"" "$body"; then
			ok "gateway sign-in metadata answers 200 and names the staging console"
		else
			bad "gateway sign-in metadata answers 200 but does not name $console as where to sign in"
		fi
	elif [ "$code" = 404 ]; then
		bad "gateway sign-in metadata answered 404: sign-in for AI apps is not on for this server. A team admin turns it on in the staging console's workspace settings."
	else
		expect "gateway sign-in metadata" 200 "$code"
	fi

	code=$(fetch "$gateway/api/install")
	expect "gateway /api/install without a key" 401 "$code"

	if [ -n "${STAGING_OPERATOR_KEY_FILE:-}" ]; then
		need STAGING_EXPECTED_VERSION "the release the server should run, such as v1.2.3"
		if [ ! -r "$STAGING_OPERATOR_KEY_FILE" ]; then
			bad "cannot read the operator key file $STAGING_OPERATOR_KEY_FILE"
		else
			# The key goes in a private header file, not on curl's command
			# line, where other users could see it.
			(umask 077 && printf 'Authorization: Bearer %s\n' "$(tr -d ' \r\n' <"$STAGING_OPERATOR_KEY_FILE")" >"$tmp/auth")
			code=$(fetch "$gateway/api/install" -H "@$tmp/auth")
			rm -f "$tmp/auth"
			if [ "$code" != 200 ]; then
				expect "gateway /api/install with the operator key" 200 "$code"
			else
				got=$(tr -d '\n' <"$body" | sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
				if [ "$got" = "$STAGING_EXPECTED_VERSION" ]; then
					ok "gateway runs $got"
				else
					bad "gateway runs ${got:-an unknown release}, expected $STAGING_EXPECTED_VERSION"
				fi
			fi
		fi
	else
		printf 'skip  gateway release check (set STAGING_OPERATOR_KEY_FILE and STAGING_EXPECTED_VERSION to run it)\n'
	fi
fi

if [ "$failed" -ne 0 ]; then
	echo "Staging is not ready: fix the checks marked FAIL before releasing to production."
	exit 1
fi
echo "Staging passed every check."
