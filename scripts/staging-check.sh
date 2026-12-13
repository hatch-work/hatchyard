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
#   STAGING_APPACCOUNTS        optional: 1 also checks that the gateway's personal
#                              sign-in endpoints (Gitea, Jenkins and the apps)
#                              answer with the expected shapes. Needs
#                              STAGING_GATEWAY_URL and STAGING_OPERATOR_KEY_FILE.
#                              It changes nothing and signs nobody in; the full
#                              check is the live test TestLiveAppAccounts.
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

# Personal sign-in (app accounts): the endpoints answer, with the shapes
# the console reads. Nothing is turned on or off: a POST without "on" is
# refused with 400 before anything changes.
if [ "${STAGING_APPACCOUNTS:-}" = 1 ]; then
	if [ -z "$gateway" ] || [ -z "${STAGING_OPERATOR_KEY_FILE:-}" ]; then
		bad "personal sign-in checks need STAGING_GATEWAY_URL and STAGING_OPERATOR_KEY_FILE"
	elif [ ! -r "$STAGING_OPERATOR_KEY_FILE" ]; then
		bad "cannot read the operator key file $STAGING_OPERATOR_KEY_FILE"
	else
		(umask 077 && printf 'Authorization: Bearer %s\n' "$(tr -d ' \r\n' <"$STAGING_OPERATOR_KEY_FILE")" >"$tmp/auth")
		# state: the personal_signin state in $body, or nothing.
		state() {
			tr -d '\n' <"$body" | sed -n 's/.*"personal_signin"[[:space:]]*:[[:space:]]*{[^}]*"state"[[:space:]]*:[[:space:]]*"\([a-z_]*\)".*/\1/p'
		}
		for block in gitea jenkins; do
			code=$(fetch "$gateway/api/bundles/$block" -H "@$tmp/auth")
			if [ "$code" = 404 ]; then
				printf 'skip  %s personal sign-in (%s is not installed on this server)\n' "$block" "$block"
				continue
			fi
			if [ "$code" != 200 ]; then
				expect "gateway /api/bundles/$block" 200 "$code"
				continue
			fi
			st=$(state)
			case "$st" in
			off | turning_on | on | turning_off | failed) ok "gateway /api/bundles/$block shows personal sign-in $st" ;;
			*) bad "gateway /api/bundles/$block answers 200 but has no personal_signin state" ;;
			esac
			code=$(fetch "$gateway/api/bundles/$block/signin-settings" -H "@$tmp/auth")
			if [ "$code" = 200 ] && grep -Eq '"on"[[:space:]]*:[[:space:]]*(true|false)' "$body"; then
				ok "gateway /api/bundles/$block/signin-settings answers 200 with on"
			elif [ "$code" = 200 ]; then
				bad "gateway /api/bundles/$block/signin-settings answers 200 but has no on"
			else
				expect "gateway /api/bundles/$block/signin-settings" 200 "$code"
			fi
			code=$(fetch "$gateway/api/bundles/$block/personal-signin" -H "@$tmp/auth" -H 'Content-Type: application/json' -X POST -d '{}')
			if [ "$code" = 400 ] && grep -q '"on"' "$body"; then
				ok "gateway /api/bundles/$block/personal-signin answers 400 asking for on"
			else
				expect "gateway /api/bundles/$block/personal-signin without on" 400 "$code"
			fi
		done
		code=$(fetch "$gateway/api/apps" -H "@$tmp/auth")
		if [ "$code" != 200 ]; then
			expect "gateway /api/apps" 200 "$code"
		else
			id=$(tr -d '\n' <"$body" | sed -n 's/^[[:space:]]*\[[[:space:]]*{[^[]*"id"[[:space:]]*:[[:space:]]*"\([0-9a-f]\{32\}\)".*/\1/p')
			if [ -z "$id" ]; then
				printf 'skip  app personal sign-in (this server has no app)\n'
			else
				code=$(fetch "$gateway/api/apps/$id" -H "@$tmp/auth")
				st=$(state)
				if [ "$code" = 200 ] && [ -n "$st" ]; then
					ok "gateway /api/apps/<id> shows personal sign-in $st"
				elif [ "$code" = 200 ]; then
					bad "gateway /api/apps/<id> answers 200 but has no personal_signin state"
				else
					expect "gateway /api/apps/<id>" 200 "$code"
				fi
				code=$(fetch "$gateway/api/apps/$id/personal-signin" -H "@$tmp/auth" -H 'Content-Type: application/json' -X POST -d '{}')
				if [ "$code" = 400 ] && grep -q '"on"' "$body"; then
					ok "gateway /api/apps/<id>/personal-signin answers 400 asking for on"
				else
					expect "gateway /api/apps/<id>/personal-signin without on" 400 "$code"
				fi
			fi
		fi
		rm -f "$tmp/auth"
	fi
fi

if [ "$failed" -ne 0 ]; then
	echo "Staging is not ready: fix the checks marked FAIL before releasing to production."
	exit 1
fi
echo "Staging passed every check."
