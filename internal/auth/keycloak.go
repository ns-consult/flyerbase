package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// KeycloakAdmin deletes users from one Keycloak realm through the admin
// REST API, for erasure (ADR-0014, section 3). It signs in as a client
// with a service account that holds the realm-management manage-users
// role, and
// since Keycloak 26.8.2 the client scope kc-admin-api.
type KeycloakAdmin struct {
	// Issuer is the realm's issuer, https://{host}/realms/{realm}: the
	// issuer of the provider links it owns.
	Issuer       string
	ClientID     string
	ClientSecret string
	HTTP         *http.Client
}

func (k *KeycloakAdmin) client() *http.Client {
	if k.HTTP != nil {
		return k.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// Owns reports whether a provider link is a user of this realm.
func (k *KeycloakAdmin) Owns(l ProviderLink) bool {
	return strings.TrimSuffix(l.Issuer, "/") == strings.TrimSuffix(k.Issuer, "/")
}

// DeleteUser deletes the realm user with id sub. A user that is already
// gone is not an error.
func (k *KeycloakAdmin) DeleteUser(ctx context.Context, sub string) error {
	base, realm, ok := strings.Cut(strings.TrimSuffix(k.Issuer, "/"), "/realms/")
	if !ok || realm == "" || strings.Contains(realm, "/") {
		return fmt.Errorf("keycloak: issuer %q is not https://{host}/realms/{realm}", k.Issuer)
	}
	tok, err := k.token(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		base+"/admin/realms/"+url.PathEscape(realm)+"/users/"+url.PathEscape(sub), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := k.client().Do(req)
	if err != nil {
		return fmt.Errorf("keycloak: delete user: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK, http.StatusNotFound:
		return nil
	}
	return fmt.Errorf("keycloak: delete user: %s", refusedAs(resp))
}

// refusedAs is the status of an answer from the admin API, with what is most
// likely missing.
func refusedAs(resp *http.Response) string {
	if resp.StatusCode == http.StatusUnauthorized {
		return resp.Status + " (since Keycloak 26.8.2 the client needs the client scope kc-admin-api)"
	}
	return resp.Status
}

func (k *KeycloakAdmin) token(ctx context.Context) (string, error) {
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {k.ClientID}, "client_secret": {k.ClientSecret}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(k.Issuer, "/")+"/protocol/openid-connect/token",
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := k.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("keycloak: token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("keycloak: token: %s", resp.Status)
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("keycloak: token: %w", err)
	}
	if out.AccessToken == "" {
		return "", errors.New("keycloak: token: no access_token")
	}
	return out.AccessToken, nil
}
