#!/usr/bin/env bash
# Keycloak half of the identity spike (#16). Needs docker, curl, jq, bc.
# Runs Keycloak in dev mode, then: realm per project, credential-less user
# ("anonymous" in the IdP), upgrade by setting a password, password sign-in
# for an ID token, the JWKS algorithms, the built-in event listeners, and the
# time to create 50 realms.
set -euo pipefail
KC_VERSION=${KC_VERSION:-26.8.3}
KC=http://localhost:8180
docker run -d --name kc-spike --network host \
  -e KC_BOOTSTRAP_ADMIN_USERNAME=admin -e KC_BOOTSTRAP_ADMIN_PASSWORD=admin \
  quay.io/keycloak/keycloak:"$KC_VERSION" start-dev --http-port 8180 >/dev/null
trap 'docker rm -f kc-spike >/dev/null' EXIT
for _ in $(seq 90); do curl -sf $KC/realms/master >/dev/null && break; sleep 2; done

AT=$(curl -s $KC/realms/master/protocol/openid-connect/token -d grant_type=password \
  -d client_id=admin-cli -d username=admin -d password=admin | jq -r .access_token)
H="Authorization: Bearer $AT"
J='content-type: application/json'

curl -sf -H "$H" -H "$J" $KC/admin/realms -d '{"realm":"acme-dev","enabled":true}'
curl -sf -H "$H" -H "$J" $KC/admin/realms/acme-dev/clients \
  -d '{"clientId":"app","publicClient":true,"directAccessGrantsEnabled":true,"redirectUris":["*"]}'

echo "== credential-less user, then upgrade by setting a password"
curl -sf -H "$H" -H "$J" $KC/admin/realms/acme-dev/users -d '{"username":"anon-1","enabled":true}'
ID=$(curl -s -H "$H" "$KC/admin/realms/acme-dev/users?username=anon-1" | jq -r '.[0].id')
curl -sf -X PUT -H "$H" -H "$J" $KC/admin/realms/acme-dev/users/"$ID"/reset-password \
  -d '{"type":"password","value":"pw-123456","temporary":false}'
curl -sf -X PUT -H "$H" -H "$J" $KC/admin/realms/acme-dev/users/"$ID" \
  -d '{"email":"a@example.com","emailVerified":true,"firstName":"A","lastName":"B"}'
curl -s $KC/realms/acme-dev/protocol/openid-connect/token -d grant_type=password -d client_id=app \
  -d username=anon-1 -d password=pw-123456 -d scope=openid \
  | jq -r .id_token | cut -d. -f2 | base64 -d 2>/dev/null | jq -c '{iss,sub,aud}' || true

echo "== JWKS algorithms"
curl -s $KC/realms/acme-dev/protocol/openid-connect/certs | jq -c '[.keys[].alg]'
echo "== built-in event listeners"
curl -s -H "$H" $KC/admin/serverinfo | jq -c '.providers.eventsListener.providers | keys'

echo "== 50 realms"
s=$(date +%s.%N)
for i in $(seq 50); do curl -s -o /dev/null -H "$H" -H "$J" $KC/admin/realms -d "{\"realm\":\"p$i\",\"enabled\":true}"; done
echo "seconds: $(echo "$(date +%s.%N)-$s" | bc)"
docker stats --no-stream --format '{{.Name}} {{.MemUsage}}' kc-spike
