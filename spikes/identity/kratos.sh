#!/usr/bin/env bash
# Ory Kratos half of the identity spike (#16). Needs docker, curl, jq,
# python3 with cryptography. Runs Kratos with a blocking registration web hook
# (hook.py) and: blocked and allowed registration, a credential-less identity,
# upgrade by adding a password, and a session tokenized to a JWT.
set -euo pipefail
cd "$(dirname "$0")"
KRATOS_VERSION=${KRATOS_VERSION:-v26.2.0}
P=http://127.0.0.1:4433
A=http://127.0.0.1:4434
python3 - <<'PY'
import json, base64
from cryptography.hazmat.primitives.asymmetric import ec
k = ec.generate_private_key(ec.SECP256R1()); n = k.private_numbers()
b = lambda i: base64.urlsafe_b64encode(i.to_bytes(32, 'big')).rstrip(b'=').decode()
json.dump({"keys": [{"kty": "EC", "crv": "P-256", "alg": "ES256", "use": "sig", "kid": "k1",
  "x": b(n.public_numbers.x), "y": b(n.public_numbers.y), "d": b(n.private_value)}]},
  open('kratos/jwks.json', 'w'))
PY
python3 hook.py > /tmp/kratos-hook.log 2>&1 &
HOOK=$!
docker run -d --name kratos-spike --network host -v "$PWD/kratos:/etc/config/kratos" \
  oryd/kratos:"$KRATOS_VERSION" serve -c /etc/config/kratos/kratos.yml --dev >/dev/null
trap 'docker rm -f kratos-spike >/dev/null; kill $HOOK; rm -f kratos/jwks.json' EXIT
sleep 6

reg() {
  F=$(curl -s $P/self-service/registration/api | jq -r .id)
  curl -s -X POST "$P/self-service/registration?flow=$F" -H 'content-type: application/json' \
    -d "{\"method\":\"password\",\"password\":\"Corr3ct-Horse-Battery-9\",\"traits\":{\"email\":\"$1\"}}"
}
echo "== allowed";  reg ok@example.com | jq -c '{session: (.session_token != null), err: .error.message}'
echo "== blocked";  reg blocked@example.com | jq -c '{session: (.session_token != null), msgs: [.ui.nodes[]?.messages[]?.text]}'

echo "== credential-less identity, then upgrade"
AID=$(curl -s $A/admin/identities -H 'content-type: application/json' -d '{"schema_id":"default","traits":{}}' | jq -r .id)
curl -s -X PUT $A/admin/identities/"$AID" -H 'content-type: application/json' \
  -d '{"schema_id":"default","state":"active","traits":{"email":"up@example.com"},"credentials":{"password":{"config":{"password":"Corr3ct-Horse-Battery-9"}}}}' >/dev/null
F=$(curl -s $P/self-service/login/api | jq -r .id)
L=$(curl -s -X POST "$P/self-service/login?flow=$F" -H 'content-type: application/json' \
  -d '{"method":"password","identifier":"up@example.com","password":"Corr3ct-Horse-Battery-9"}')
echo "$L" | jq -c "{same_identity: (.session.identity.id == \"$AID\")}"

echo "== session tokenized as JWT"
curl -s "$P/sessions/whoami?tokenize_as=flyer" -H "X-Session-Token: $(echo "$L" | jq -r .session_token)" \
  | jq -r .tokenized | cut -d. -f2 | base64 -d 2>/dev/null || true
echo
