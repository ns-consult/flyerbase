# shellcheck shell=bash
# Signs a person in at a Keycloak as a browser does, in two steps, so that what
# serves it can change between them. hack/identity-drill.sh sources this.
#
#   ID_URL    where people reach it, as in the chart's url
#   ID_AT     HOST:PORT that really answers, such as a port-forward

id_curl() { curl -sS -m 20 --connect-to "::$ID_AT" "$@"; }

# open_sign_in REALM DIR: the sign-in page. DIR keeps the browser's cookies.
open_sign_in() {
  local dir=$2 verifier challenge
  rm -rf "$dir" && mkdir -p "$dir"
  verifier=$(openssl rand -hex 32)
  echo "$verifier" >"$dir/verifier"
  challenge=$(printf '%s' "$verifier" | openssl dgst -sha256 -binary | openssl base64 -A | tr '+/' '-_' | tr -d '=')
  id_curl -b "$dir/cookies" -c "$dir/cookies" -o "$dir/page" -G "$ID_URL/realms/$1/protocol/openid-connect/auth" \
    -d client_id=flyerbase-web -d response_type=code -d 'scope=openid' -d state=s -d "code_challenge=$challenge" -d code_challenge_method=S256 \
    --data-urlencode redirect_uri=http://localhost/signed-in || return 1
  # The form's address, whose & are written as &amp;.
  sed -n 's/.*<form[^>]* action="\([^"]*\)".*/\1/p' "$dir/page" | sed 's/&amp;/\&/g' | head -1 >"$dir/action"
  [ -s "$dir/action" ] || { echo "no sign-in form at $ID_URL" >&2; return 1; }
}

# finish_sign_in REALM DIR USER PASSWORD: the token answer, as JSON.
finish_sign_in() {
  local dir=$2 to code
  to=$(id_curl -b "$dir/cookies" -c "$dir/cookies" -o "$dir/page" -w '%{redirect_url}' "$(cat "$dir/action")" \
    --data-urlencode "username=$3" --data-urlencode "password=$4" -d credentialId=) || return 1
  code=$(sed -n 's/.*[?&]code=\([^&]*\).*/\1/p' <<<"$to")
  [ -n "$code" ] || { echo "no code after the sign-in form, went to: ${to%%\?*}" >&2; return 1; }
  id_curl "$ID_URL/realms/$1/protocol/openid-connect/token" -d grant_type=authorization_code -d client_id=flyerbase-web \
    -d "code=$code" -d "code_verifier=$(cat "$dir/verifier")" --data-urlencode redirect_uri=http://localhost/signed-in
}

# refresh_sign_in REALM REFRESH_TOKEN: a new token answer.
refresh_sign_in() {
  id_curl "$ID_URL/realms/$1/protocol/openid-connect/token" -d grant_type=refresh_token -d client_id=flyerbase-web --data-urlencode "refresh_token=$2"
}

# claim NAME: that claim of the JWT on stdin.
claim() {
  jq -rR --arg n "$1" 'split(".")[1] | gsub("-"; "+") | gsub("_"; "/") | . + ("=" * ((4 - length % 4) % 4)) | @base64d | fromjson[$n] // empty'
}
