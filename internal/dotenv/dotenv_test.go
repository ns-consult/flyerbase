package dotenv

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) string {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	got, err := Files(write(".env", "\ufeff# who\r\nPLAIN=a b \r\nexport URL = https://x.example/#top # the page\nEMPTY=\nNOTHING= # none\nHASH='a # b'\n"+
		"KEY=\"one\\ntwo \\\"q\\\" \\\\n $HOME\" # key\nSINGLE='a\\nb'\nPEM=\"-----\nline\n-----\"\nEQ=a=b==\nPLACE=Austin"), write(".env.prod", "PLACE=Berlin\n"))
	want := map[string]string{"PLAIN": "a b", "URL": "https://x.example/", "EMPTY": "", "NOTHING": "", "HASH": "a # b",
		"KEY": "one\ntwo \"q\" \\n $HOME", "SINGLE": `a\nb`, "PEM": "-----\nline\n-----", "EQ": "a=b==", "PLACE": "Berlin"}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("got %v and\n%q\nwant\n%q", err, got, want)
	}
	for text, part := range map[string]string{
		"A=1\nhunter2":            "line 2 isn't NAME=value",
		"1A=hunter2":              "line 1 isn't",
		"A=\"x\ny\"\nB='hunter2":  "line 3: the value of B has no closing",
		"A='hunter2' and hunter2": "something after the value of A",
	} {
		_, err := Files(write("wrong", text))
		if err == nil || !strings.Contains(err.Error(), part) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%q: got %v, want %q", text, err, part)
		}
	}
}
