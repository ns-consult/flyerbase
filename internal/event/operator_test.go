package event

import (
	"errors"
	"net/http/httptest"
	"testing"
)

func TestOperator(t *testing.T) {
	e, err := New(ConfigUpdated, "config/app", Origin{Source: "//t", AuthType: AuthSystem, AuthID: "flyerbase-cli", Operator: "ann"}, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Validate(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/", nil)
	ToHTTP(e, r)
	if back, err := FromHTTP(r); err != nil || back.Operator != "ann" {
		t.Fatalf("%+v, %v", back, err)
	}
	if v, ok := e.Attribute("operator"); !ok || v != "ann" {
		t.Fatal(v)
	}
	e.AuthType, e.AuthID = AuthUser, "ben"
	if err := e.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a user's event with an operator: %v", err)
	}
}
