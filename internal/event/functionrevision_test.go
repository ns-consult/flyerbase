package event

import (
	"errors"
	"net/http/httptest"
	"strings"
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

func TestImportedGoesByHeader(t *testing.T) {
	e, err := New(UserCreated, "users/alice", Origin{Source: "//t", AuthType: AuthSystem}, map[string]any{"uid": "alice"})
	if err != nil {
		t.Fatal(err)
	}
	for _, imported := range []bool{false, true} {
		e.Imported = imported
		r := httptest.NewRequest("POST", "/", strings.NewReader(string(e.Data)))
		ToHTTP(e, r)
		back, err := FromHTTP(r)
		if err != nil || back.Imported != imported {
			t.Errorf("imported %v came back as %+v, %v", imported, back, err)
		}
		if v, ok := e.Attribute("imported"); ok != imported || ok && v != "true" {
			t.Errorf("attribute %q, %v", v, ok)
		}
	}
}
