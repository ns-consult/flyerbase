package messaging

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"golang.org/x/oauth2"
)

type noAnswer struct{ err error }

func (n noAnswer) RoundTrip(*http.Request) (*http.Response, error) { return nil, n.err }

// An error ends up in a receipt, and an address has the device's token in it.
func TestUnsentErrorsHaveNoAddress(t *testing.T) {
	ctx := context.Background()
	client := &http.Client{Transport: noAnswer{io.ErrUnexpectedEOF}}
	vapid, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	apnsKey, _ := p8(t)
	secret := strings.Repeat("5ec2e7", 11)
	browser := newBrowser(t, "https://push.example/send/"+secret)
	insecure := newBrowser(t, "http://push.example/send/"+secret)
	web := &WebPushProvider{Key: vapid, Subject: "mailto:ops@example.com", Client: client}
	for _, c := range []struct {
		name    string
		p       Provider
		token   string
		noReply bool
	}{
		{"web push", web, browser.token, true},
		{"web push over http", web, insecure.token, false},
		{"apns", &APNsProvider{Key: apnsKey, KeyID: "ABC123DEFG", TeamID: "TEAM123456", Topic: "com.example.flyers", Client: client}, secret, true},
		{"fcm", &FCMProvider{ProjectID: "flyers", Tokens: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "x"}), Client: client}, secret, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := c.p.Send(ctx, Delivery{MessageID: "m1", Token: Registration{Token: c.token}, Message: Message{Notification: &Notification{Title: "hi"}}})
			if err == nil || strings.Contains(err.Error(), "5ec2e7") || strings.Contains(err.Error(), "://") {
				t.Fatalf("error %v, want one without the address", err)
			}
			if c.noReply && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("error %v doesn't say why there was no answer", err)
			}
		})
	}
}
