// Command quickstart is the Go half of the quickstart (docs/quickstart.md):
// it writes a note as alice, reads it back, lists her notes, and shows that
// bob can't read it until she shares it. Run flyerbase-emulator first:
//
//	go run ./cmd/flyerbase-emulator -rules examples/quickstart/rules -types notes=Note
//	go run ./examples/quickstart/go
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log"
	"time"

	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// emulatorToken is what the emulator accepts as a token: it trusts the
// claims without a signature, as Firebase's emulators do. A real
// deployment takes tokens from the Auth API.
func emulatorToken(uid string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + uid + `"}`))
}

func main() {
	url := flag.String("url", "http://127.0.0.1:8090", "emulator URL")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err := run(ctx, *url)
	cancel()
	if err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, url string) error {
	alice := flyerbase.New(url, flyerbase.StaticToken(emulatorToken("alice")))
	bob := flyerbase.New(url, flyerbase.StaticToken(emulatorToken("bob")))

	note := alice.Collection("notes").Doc(fmt.Sprintf("n%d", time.Now().UnixNano()))
	res, err := note.Create(ctx, flyerbase.Data{"owner": "alice", "text": "Buy milk"})
	if err != nil {
		return err
	}
	snap, err := note.Get(ctx, flyerbase.MinVersion(res.Version))
	if err != nil {
		return err
	}
	fmt.Printf("alice wrote %s: %v (version %d)\n", snap.Path, snap.Data["text"], snap.Version)

	docs, err := alice.Collection("notes").Where(flyerbase.Where("owner", "==", "alice")).All(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("alice has %d notes\n", len(docs))

	_, err = bob.Doc(snap.Path).Get(ctx)
	var fe *flyerbase.Error
	if errors.As(err, &fe) {
		fmt.Printf("bob reading it: %d %s\n", fe.Status, fe.Message)
	} else if err != nil {
		return err
	}

	up, err := note.Update(ctx, flyerbase.Data{"shared": true})
	if err != nil {
		return err
	}
	shared, err := bob.Doc(snap.Path).Get(ctx, flyerbase.MinVersion(up.Version))
	if err != nil {
		return err
	}
	fmt.Printf("after alice shares it, bob reads: %v\n", shared.Data["text"])
	return nil
}
