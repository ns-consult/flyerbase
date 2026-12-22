package event

import (
	"errors"
	"net/http/httptest"
	"testing"
)

func TestFunctionRevision(t *testing.T) {
	e, err := New(DocumentUpdated, "documents/a/b", Origin{Source: "//t", AuthType: AuthWorkload, AuthID: "publisher",
		FunctionRevision: "publisher-00007"}, map[string]any{"old": map[string]any{}, "new": map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Validate(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/", nil)
	ToHTTP(e, r)
	if r.Header.Get("Ce-Functionrevision") != "publisher-00007" {
		t.Fatalf("headers %v", r.Header)
	}
	if v, ok := e.Attribute("functionrevision"); !ok || v != "publisher-00007" {
		t.Fatal(v)
	}
	e.AuthType, e.AuthID = AuthUser, "alice"
	if err := e.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a user event with a function revision: %v", err)
	}
}
