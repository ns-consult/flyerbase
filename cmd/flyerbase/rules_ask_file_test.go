package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func askFileRand(prefix string) string {
	return prefix + strconv.Itoa(1000+rand.IntN(900000))
}

func askFileRuleset(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	schema := `entity User;
entity Guest;
entity Collection;
entity Post in [Collection] = {
  owner: User,
  title: String,
};
entity Folder in [Folder];
entity StorageObject in [Folder] = {
  path: String,
  size: Long,
  contentType: String,
  owner?: User,
};

type RequestContext = {
  now: datetime,
  updateMask?: Set<String>,
};

action get, create, update appliesTo {
  principal: [User, Guest],
  resource: [Post],
  context: RequestContext,
};

action readObject, writeObject, deleteObject appliesTo {
  principal: [User, Guest],
  resource: [StorageObject],
  context: RequestContext,
};
`
	policies := `@id("owner-upload-image")
permit (principal is User, action == Action::"writeObject", resource in Folder::"users")
when {
  resource has owner && resource.owner == principal &&
  resource.size < 5242880 && resource.contentType like "image/*"
};

@id("team-upload-pdf")
permit (principal is User, action == Action::"writeObject", resource in Folder::"teams")
when {
  resource has owner && resource.owner == principal &&
  resource.size <= 1048576 && resource.contentType == "application/pdf"
};

@id("public-read")
permit (principal, action == Action::"readObject", resource in Folder::"public");

@id("owner-read-delete")
permit (principal is User, action in [Action::"readObject", Action::"deleteObject"], resource is StorageObject)
when { resource has owner && resource.owner == principal };

@id("post-read")
permit (principal is User, action == Action::"get", resource is Post)
when { resource.owner == principal };

@id("post-update-title")
permit (principal is User, action == Action::"update", resource is Post)
when {
  resource.owner == principal &&
  context has updateMask && context.updateMask.contains("title")
};

@id("post-create")
permit (principal is User, action == Action::"create", resource is Post)
when { resource.owner == principal };
`
	if err := os.WriteFile(filepath.Join(dir, "schema.cedarschema"), []byte(schema), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "storage.cedar"), []byte(policies), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func askFileEntities(t *testing.T, extra ...map[string]any) string {
	t.Helper()
	items := []map[string]any{
		{"type": "User", "id": "alice", "properties": map[string]any{}},
		{"type": "User", "id": "bob", "properties": map[string]any{}},
		{"type": "Guest", "id": "anon", "properties": map[string]any{}},
		{"type": "Collection", "id": "posts", "properties": map[string]any{}},
		{
			"type":       "Post",
			"id":         "p1",
			"properties": map[string]any{"owner": "alice", "title": "hi"},
			"parents":    []map[string]string{{"type": "Collection", "id": "posts"}},
		},
	}
	items = append(items, extra...)
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "entities.json")
	if err := os.WriteFile(f, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func runAskFileCmd(args ...string) (string, string, error) {
	var out, errBuf bytes.Buffer
	err := rulesAsk(args, &out, &errBuf)
	return strings.TrimSpace(out.String()), strings.TrimSpace(errBuf.String()), err
}

func runTestFileCmd(args ...string) (string, string, error) {
	var out, errBuf bytes.Buffer
	err := rulesTest(args, &out, &errBuf)
	return strings.TrimSpace(out.String()), strings.TrimSpace(errBuf.String()), err
}

// TestAskFileDemo prints how flyerbase rules ask evaluates StorageObject paths
// for an owner, another user, and a guest, and rejects missing required flags.
func TestAskFileDemo(t *testing.T) {
	rulesDir := askFileRuleset(t)
	entFile := askFileEntities(t)

	out1, _, err1 := runAskFileCmd("-entities", entFile, "-size", "2048", "-type", "image/png", rulesDir, "User::alice", "writeObject", "StorageObject::users/alice/a.png")
	fmt.Printf("alice writeObject users/alice/a.png (2048 image/png) -> %s (err=%v)\n", out1, err1)

	out2, _, err2 := runAskFileCmd("-entities", entFile, "-size", "2048", "-type", "image/png", rulesDir, "User::bob", "writeObject", "StorageObject::users/alice/a.png")
	fmt.Printf("bob writeObject users/alice/a.png (2048 image/png) -> %s (err=%v)\n", out2, err2)

	out3, _, err3 := runAskFileCmd("-entities", entFile, rulesDir, "Guest::anon", "readObject", "StorageObject::public/logo.png")
	fmt.Printf("guest readObject public/logo.png -> %s (err=%v)\n", out3, err3)

	_, _, err4 := runAskFileCmd("-entities", entFile, rulesDir, "User::alice", "writeObject", "StorageObject::users/alice/a.png")
	fmt.Printf("alice writeObject without -size/-type -> err=%v\n", err4)

	if err1 != nil || !strings.HasPrefix(out1, "yes:") {
		t.Fatalf("alice writeObject: out=%q err=%v, want yes", out1, err1)
	}
	if err2 != nil || !strings.HasPrefix(out2, "no:") {
		t.Fatalf("bob writeObject: out=%q err=%v, want no", out2, err2)
	}
	if err3 != nil || !strings.HasPrefix(out3, "yes:") {
		t.Fatalf("guest readObject: out=%q err=%v, want yes", out3, err3)
	}
	if err4 == nil {
		t.Fatal("writeObject without -size/-type: want error, got nil")
	}
}

// TestAskFileOwnersFoldersAndLimits checks folder chain synthesis, owner
// assignment with default and custom -owner-folders, and both sides of size
// and contentType limits.
func TestAskFileOwnersFoldersAndLimits(t *testing.T) {
	rulesDir := askFileRuleset(t)
	alice := askFileRand("alice_")
	bob := askFileRand("bob_")
	entFile := askFileEntities(t,
		map[string]any{"type": "User", "id": alice, "properties": map[string]any{}},
		map[string]any{"type": "User", "id": bob, "properties": map[string]any{}},
	)
	img := askFileRand("pic_") + ".png"

	// Default -owner-folders ("users"): deep nested path gets owner and full Folder chain.
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{
			"owner-nested-zero-bytes",
			[]string{"-entities", entFile, "-size", "0", "-type", "image/png", rulesDir, "User::" + alice, "writeObject", "StorageObject::users/" + alice + "/sub/deep/" + img},
			"yes:",
		},
		{
			"owner-just-under-limit",
			[]string{"-entities", entFile, "-size", "5242879", "-type", "image/jpeg", rulesDir, "User::" + alice, "writeObject", "StorageObject::users/" + alice + "/" + img},
			"yes:",
		},
		{
			"owner-at-limit-denied",
			[]string{"-entities", entFile, "-size", "5242880", "-type", "image/jpeg", rulesDir, "User::" + alice, "writeObject", "StorageObject::users/" + alice + "/" + img},
			"no:",
		},
		{
			"owner-wrong-type-denied",
			[]string{"-entities", entFile, "-size", "100", "-type", "application/pdf", rulesDir, "User::" + alice, "writeObject", "StorageObject::users/" + alice + "/" + img},
			"no:",
		},
		{
			"other-user-denied",
			[]string{"-entities", entFile, "-size", "100", "-type", "image/png", rulesDir, "User::" + bob, "writeObject", "StorageObject::users/" + alice + "/" + img},
			"no:",
		},
		{
			"shallow-users-file-has-no-owner",
			[]string{"-entities", entFile, "-size", "100", "-type", "image/png", rulesDir, "User::" + alice, "writeObject", "StorageObject::users/" + alice + ".png"},
			"no:",
		},
		{
			"owner-read-without-size-type",
			[]string{"-entities", entFile, rulesDir, "User::" + alice, "readObject", "StorageObject::users/" + alice + "/" + img},
			"yes:",
		},
		{
			"other-read-without-size-type",
			[]string{"-entities", entFile, rulesDir, "User::" + bob, "readObject", "StorageObject::users/" + alice + "/" + img},
			"no:",
		},
		{
			"guest-public-read",
			[]string{"-entities", entFile, rulesDir, "Guest::anon", "readObject", "StorageObject::public/assets/" + img},
			"yes:",
		},
		{
			"guest-private-read-denied",
			[]string{"-entities", entFile, rulesDir, "Guest::anon", "readObject", "StorageObject::users/" + alice + "/" + img},
			"no:",
		},
		{
			"custom-owner-folders-teams-allowed",
			[]string{"-entities", entFile, "-owner-folders", "teams,flyers", "-size", "1024", "-type", "application/pdf", rulesDir, "User::" + alice, "writeObject", "StorageObject::teams/" + alice + "/doc.pdf"},
			"yes:",
		},
		{
			"custom-owner-folders-users-no-longer-owned",
			[]string{"-entities", entFile, "-owner-folders", "teams", "-size", "1024", "-type", "image/png", rulesDir, "User::" + alice, "writeObject", "StorageObject::users/" + alice + "/" + img},
			"no:",
		},
		{
			"empty-owner-folders-disables-owner",
			[]string{"-entities", entFile, "-owner-folders", "", rulesDir, "User::" + alice, "readObject", "StorageObject::users/" + alice + "/" + img},
			"no:",
		},
	} {
		out, _, err := runAskFileCmd(tc.args...)
		if err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
			continue
		}
		if !strings.HasPrefix(out, tc.want) {
			t.Errorf("%s: got %q, want prefix %q", tc.name, out, tc.want)
		}
	}
}

// TestAskFileMissingFlagsAndBadPaths checks errors when -size or -type is
// missing for a policy that inspects it, invalid -size values, and invalid
// upload paths.
func TestAskFileMissingFlagsAndBadPaths(t *testing.T) {
	rulesDir := askFileRuleset(t)
	entFile := askFileEntities(t)

	// Missing -size when writeObject policy checks resource.size.
	if _, _, err := runAskFileCmd("-entities", entFile, "-type", "image/png", rulesDir, "User::alice", "writeObject", "StorageObject::users/alice/a.png"); err == nil || !strings.Contains(err.Error(), "-size") {
		t.Errorf("missing -size: got err=%v, want error naming -size", err)
	}
	// Missing -type when writeObject policy checks resource.contentType.
	if _, _, err := runAskFileCmd("-entities", entFile, "-size", "1024", rulesDir, "User::alice", "writeObject", "StorageObject::users/alice/a.png"); err == nil || !strings.Contains(err.Error(), "-type") {
		t.Errorf("missing -type: got err=%v, want error naming -type", err)
	}
	// Missing both -size and -type.
	if _, _, err := runAskFileCmd("-entities", entFile, rulesDir, "User::alice", "writeObject", "StorageObject::users/alice/a.png"); err == nil || !strings.Contains(err.Error(), "-size") || !strings.Contains(err.Error(), "-type") {
		t.Errorf("missing both: got err=%v, want error naming -size/-type", err)
	}

	// Negative or non-integer -size.
	for _, badSize := range []string{"-1", "abc", "1.5", "9223372036854775808"} {
		if _, _, err := runAskFileCmd("-entities", entFile, "-size", badSize, "-type", "image/png", rulesDir, "User::alice", "writeObject", "StorageObject::users/alice/a.png"); err == nil {
			t.Errorf("bad -size %q: want error, got nil", badSize)
		}
	}

	// Storage checks the byte length, then subject.Object rejects empty segments.
	limit := "public/" + strings.Repeat("é", 508) + "z"
	for _, path := range []string{limit, "public/..notes", "public/a b/été.png"} {
		out, _, err := runAskFileCmd("-entities", entFile, rulesDir, "Guest::anon", "readObject", "StorageObject::"+path)
		if err != nil || !strings.HasPrefix(out, "yes:") {
			t.Errorf("valid %d-byte path: got %q, %v", len(path), out, err)
		}
	}

	// Invalid object paths that no upload could have.
	for _, badPath := range []string{
		"/users/alice/a.png",
		limit + "z", "public/a//b", "users/alice/\x7f", "users/alice/\xff", "public/a\tb",
		"users/alice/",
		"users/../bob/a.png",
		"users/./a.png",
		"",
		"users/alice/\x00bad.png",
	} {
		if _, _, err := runAskFileCmd("-entities", entFile, "-size", "100", "-type", "image/png", rulesDir, "User::alice", "writeObject", "StorageObject::"+badPath); err == nil {
			t.Errorf("invalid path %q: want error, got nil", badPath)
		}
	}
}

// TestAskFileInEntitiesAndNonFile checks that if -entities already describes
// the file, it is taken from there and -size/-type are errors, as for non-file
// resources.
func TestAskFileInEntitiesAndNonFile(t *testing.T) {
	rulesDir := askFileRuleset(t)
	entFile := askFileEntities(t,
		map[string]any{"type": "Folder", "id": "users", "properties": map[string]any{}},
		map[string]any{"type": "Folder", "id": "users/alice", "properties": map[string]any{}, "parents": []map[string]string{{"type": "Folder", "id": "users"}}},
		map[string]any{
			"type": "StorageObject",
			"id":   "users/alice/stored.png",
			"properties": map[string]any{
				"path":        "users/alice/stored.png",
				"size":        128,
				"contentType": "image/png",
				"owner":       "alice",
			},
			"parents": []map[string]string{{"type": "Folder", "id": "users/alice"}},
		},
	)

	// Taken from entities without -size/-type -> succeeds.
	out, _, err := runAskFileCmd("-entities", entFile, rulesDir, "User::alice", "writeObject", "StorageObject::users/alice/stored.png")
	if err != nil || !strings.HasPrefix(out, "yes:") {
		t.Fatalf("entity-described file without flags: out=%q err=%v, want yes", out, err)
	}
	// Passing -size or -type when file is already in -entities -> error (not undefined flag).
	if _, _, err := runAskFileCmd("-entities", entFile, "-size", "128", rulesDir, "User::alice", "writeObject", "StorageObject::users/alice/stored.png"); err == nil || strings.Contains(err.Error(), "not defined") {
		t.Errorf("entity-described file with -size: got err=%v, want rejection error", err)
	}
	if _, _, err := runAskFileCmd("-entities", entFile, "-type", "image/png", rulesDir, "User::alice", "writeObject", "StorageObject::users/alice/stored.png"); err == nil || strings.Contains(err.Error(), "not defined") {
		t.Errorf("entity-described file with -type: got err=%v, want rejection error", err)
	}

	// Non-file resource with -size or -type -> error (not undefined flag).
	if _, _, err := runAskFileCmd("-entities", entFile, "-size", "10", rulesDir, "User::alice", "get", "Post::p1"); err == nil || strings.Contains(err.Error(), "not defined") {
		t.Errorf("Post with -size: got err=%v, want rejection error", err)
	}
	if _, _, err := runAskFileCmd("-entities", entFile, "-type", "image/png", rulesDir, "User::alice", "get", "Post::p1"); err == nil || strings.Contains(err.Error(), "not defined") {
		t.Errorf("Post with -type: got err=%v, want rejection error", err)
	}
	// A different file not in -entities is still synthesized when -size/-type are given.
	if out, _, err := runAskFileCmd("-entities", entFile, "-size", "256", "-type", "image/png", rulesDir, "User::alice", "writeObject", "StorageObject::users/alice/new.png"); err != nil || !strings.HasPrefix(out, "yes:") {
		t.Errorf("synthesized file alongside entity-described file: out=%q err=%v", out, err)
	}
	// Existing document questions stay unchanged.
	if out, _, err := runAskFileCmd("-entities", entFile, rulesDir, "User::alice", "get", "Post::p1"); err != nil || !strings.HasPrefix(out, "yes:") {
		t.Errorf("alice get Post::p1: out=%q err=%v", out, err)
	}
	if out, _, err := runAskFileCmd("-entities", entFile, "-fields", "title", rulesDir, "User::alice", "update", "Post::p1"); err != nil || !strings.HasPrefix(out, "yes:") {
		t.Errorf("alice update Post::p1 -fields title: out=%q err=%v", out, err)
	}
	if out, _, err := runAskFileCmd("-entities", entFile, "-document", `{"owner":"alice","title":"new"}`, rulesDir, "User::alice", "create", "Post::p2"); err != nil || !strings.HasPrefix(out, "yes:") {
		t.Errorf("alice create Post::p2: out=%q err=%v", out, err)
	}
}

// TestAskFileRulesTestWithAndCoverage checks `with <size> <type>` in
// flyerbase rules test, trailing comments, -owner-folders, -coverage, and
// failing lines that omit required file attributes.
func TestAskFileRulesTestWithAndCoverage(t *testing.T) {
	rulesDir := askFileRuleset(t)
	entFile := askFileEntities(t)
	qFile := filepath.Join(t.TempDir(), "files.questions")
	questions := strings.Join([]string{
		`yes User::alice writeObject StorageObject::users/alice/a.png with 2048 image/png # owner upload`,
		`no User::alice writeObject StorageObject::users/alice/big.png with 9999999 image/png # over size limit`,
		`no User::bob writeObject StorageObject::users/alice/a.png with 2048 image/png`,
		`yes Guest::anon readObject StorageObject::public/logo.png # public file`,
		`yes User::alice deleteObject StorageObject::users/alice/a.png`,
	}, "\n") + "\n"
	if err := os.WriteFile(qFile, []byte(questions), 0o600); err != nil {
		t.Fatal(err)
	}

	out, _, err := runTestFileCmd("-entities", entFile, "-coverage", rulesDir, qFile)
	if err != nil {
		t.Fatalf("rules test failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "5 of 5 as expected") {
		t.Errorf("expected 5 of 5 as expected, got:\n%s", out)
	}
	if !strings.Contains(out, "3 of 7 policies decided an answer") {
		t.Errorf("expected 3 of 7 policies decided an answer in coverage output, got:\n%s", out)
	}

	// Custom -owner-folders in rules test.
	qTeam := filepath.Join(t.TempDir(), "team.questions")
	if err := os.WriteFile(qTeam, []byte("yes User::alice writeObject StorageObject::teams/alice/r.pdf with 1024 application/pdf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, _, err := runTestFileCmd("-entities", entFile, "-owner-folders", "teams", rulesDir, qTeam); err != nil || !strings.Contains(out, "1 of 1 as expected") {
		t.Errorf("rules test -owner-folders teams: err=%v out=%s", err, out)
	}

	// Question about a file that says too little counts as failed and its line says why.
	qShort := filepath.Join(t.TempDir(), "short.questions")
	shortBody := "yes User::alice writeObject StorageObject::users/alice/a.png\n"
	if err := os.WriteFile(qShort, []byte(shortBody), 0o600); err != nil {
		t.Fatal(err)
	}
	outShort, _, errShort := runTestFileCmd("-entities", entFile, rulesDir, qShort)
	if errShort == nil {
		t.Fatalf("rules test missing with: want failure, got nil\n%s", outShort)
	}
	if !strings.Contains(outShort, "0 of 1 as expected") || (!strings.Contains(outShort, "-size") && !strings.Contains(outShort, "size")) {
		t.Errorf("rules test missing with output did not report failure and reason:\n%s", outShort)
	}
}

// TestAskFileDocs checks that docs/rules.md has a StorageObject example with an
// owner, somebody else, and a guest.
func TestAskFileDocs(t *testing.T) {
	raw, err := os.ReadFile("../../docs/rules.md")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	people := map[string]bool{}
	for _, word := range strings.Fields(s) {
		if _, id, ok := strings.Cut(word, "User::"); ok && id != "" {
			people[strings.Trim(id, "\x60.,'\"")] = true
		}
	}
	if len(people) < 2 || !strings.Contains(s, "StorageObject::") || !strings.Contains(s, "-size") || !strings.Contains(s, "-type") || !strings.Contains(s, "Guest::") {
		t.Error("docs/rules.md must show a StorageObject:: example with -size, -type, an owner, another user, and a Guest::")
	}
}

// TestAskFileUnchanged verifies that existing document questions in rules ask
// keep their answers unchanged.
func TestAskFileUnchanged(t *testing.T) {
	rulesDir := askFileRuleset(t)
	entFile := askFileEntities(t)

	if out, _, err := runAskFileCmd("-entities", entFile, rulesDir, "User::alice", "get", "Post::p1"); err != nil || !strings.HasPrefix(out, "yes:") {
		t.Errorf("alice get Post::p1: out=%q err=%v", out, err)
	}
	if out, _, err := runAskFileCmd("-entities", entFile, "-fields", "title", rulesDir, "User::alice", "update", "Post::p1"); err != nil || !strings.HasPrefix(out, "yes:") {
		t.Errorf("alice update Post::p1 -fields title: out=%q err=%v", out, err)
	}
	if out, _, err := runAskFileCmd("-entities", entFile, "-document", `{"owner":"alice","title":"new"}`, rulesDir, "User::alice", "create", "Post::p2"); err != nil || !strings.HasPrefix(out, "yes:") {
		t.Errorf("alice create Post::p2: out=%q err=%v", out, err)
	}
}

func askFilePolicies(t *testing.T, policies string) string {
	t.Helper()
	dir := askFileRuleset(t)
	if err := os.WriteFile(filepath.Join(dir, "storage.cedar"), []byte(policies), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

const askFileRestrictions = `
@id("allow-file")
permit (principal is User, action in [Action::"readObject", Action::"writeObject", Action::"deleteObject"], resource is StorageObject);
@id("large")
forbid (principal, action == Action::"readObject", resource is StorageObject)
when { resource.size > 17 };
@id("archived")
forbid (principal, action == Action::"deleteObject", resource is StorageObject)
when { resource.contentType == "application/zip" };
`

func TestAskFilePolicyInputs(t *testing.T) {
	ent := askFileEntities(t)
	obj := "StorageObject::files/" + askFileRand("example")
	for _, tc := range []struct {
		rules, action string
		flags         []string
		want          string
	}{
		{askFileRestrictions, "writeObject", nil, "yes:"},
		{askFileRestrictions, "readObject", nil, "-size"},
		{askFileRestrictions, "readObject", []string{"-size", "17"}, "yes:"},
		{askFileRestrictions, "readObject", []string{"-size", "18"}, "no:"},
		{askFileRestrictions, "deleteObject", nil, "-type"},
		{askFileRestrictions, "deleteObject", []string{"-type", "text/plain"}, "yes:"},
		{askFileRestrictions, "deleteObject", []string{"-type", "application/zip"}, "no:"},
		{`permit(principal, action == Action::"writeObject", resource is StorageObject) when { resource.size == 0 };`, "writeObject", []string{"-size", "0"}, "yes:"},
		{`permit(principal, action == Action::"writeObject", resource is StorageObject) when { resource.contentType == "image/gif" };`, "writeObject", []string{"-type", "image/gif"}, "yes:"},
	} {
		args := append([]string{"-entities", ent}, tc.flags...)
		out, _, err := runAskFileCmd(append(args, askFilePolicies(t, tc.rules), "User::alice", tc.action, obj)...)
		if strings.HasPrefix(tc.want, "-") {
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s %v expected missing %s, got %q %v", tc.action, tc.flags, tc.want, out, err)
			}
		} else if err != nil || !strings.HasPrefix(out, tc.want) {
			t.Errorf("%s %v want %s, got %q %v", tc.action, tc.flags, tc.want, out, err)
		}
	}
}

func TestAskFilePathAndAncestors(t *testing.T) {
	ent := askFileEntities(t)
	middle := "users/alice/" + askFileRand("group-")
	file := middle + "/one/two/" + askFileRand("café-") + ".png"
	dir := askFilePolicies(t, fmt.Sprintf(`
permit(principal, action == Action::"readObject", resource is StorageObject)
when { resource.path == %q };
permit(principal, action == Action::"deleteObject", resource in Folder::%q);
`, file, middle))
	for _, tc := range []struct{ action, path, want string }{
		{"readObject", file, "yes:"},
		{"readObject", file + ".bak", "no:"},
		{"deleteObject", file, "yes:"},
		{"deleteObject", middle + "/short", "yes:"},
		{"deleteObject", middle + "-other/one/two/photo", "no:"},
		{"deleteObject", middle, "no:"},
	} {
		out, _, err := runAskFileCmd("-entities", ent, dir, "User::alice", tc.action, "StorageObject::"+tc.path)
		if err != nil || !strings.HasPrefix(out, tc.want) {
			t.Errorf("%s %s: want %s, got %q %v", tc.action, tc.path, tc.want, out, err)
		}
	}
}

func TestAskFileQuestionErrors(t *testing.T) {
	dir := askFilePolicies(t, askFileRestrictions)
	ent := askFileEntities(t, map[string]any{"type": "StorageObject", "id": "stored.bin", "properties": map[string]any{"size": 3, "contentType": "image/png", "path": "stored.bin"}})
	f := filepath.Join(t.TempDir(), "objects.questions")
	run := func(lines ...string) (string, error) {
		t.Helper()
		if err := os.WriteFile(f, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		out, _, err := runTestFileCmd("-entities", ent, "-coverage", dir, f)
		return out, err
	}
	out, err := run("# questions", "yes User::alice readObject StorageObject::one", "yes User::alice deleteObject StorageObject::two",
		"yes User::alice writeObject StorageObject::a/../b",
		"yes User::alice readObject StorageObject::stored.bin",
		"no User::alice readObject StorageObject::three with 18 text/plain # large",
		"no User::alice deleteObject StorageObject::four with 2 application/zip # archived")
	if err == nil || !strings.Contains(out, "3 of 6 as expected") || !strings.Contains(out, "3 of 3 policies decided an answer") {
		t.Fatalf("three failures and three deciding policies expected, got %v\n%s", err, out)
	}
	for i, hints := range [][]string{{"size", "byte"}, {"type", "mime"}, {"path", "object", "file", "segment", ".."}} {
		marker := fmt.Sprintf(":%d:", i+2)
		_, after, found := strings.Cut(out, marker)
		_, after, _ = strings.Cut(after, "\n")
		reason, _, _ := strings.Cut(after, "\n")
		matched := false
		for _, hint := range hints {
			if strings.Contains(strings.ToLower(reason), hint) {
				matched = true
			}
		}
		if !found || !matched {
			t.Errorf("missing diagnostic on line %d: %s", i+2, out)
		}
	}
	for _, q := range []string{
		"yes User::alice readObject StorageObject::stored.bin with 3 image/png",
		"yes User::alice writeObject StorageObject::one with",
		"yes User::alice writeObject StorageObject::one with 1",
		"yes User::alice writeObject StorageObject::one with -1 image/png",
		"yes User::alice writeObject StorageObject::one with bad image/png",
		"yes User::alice writeObject StorageObject::one with 1 image/png extra",
	} {
		out, err := run(q, "yes User::alice writeObject StorageObject::two with 1 image/png # ok")
		if err == nil || !strings.Contains(out, ":1:") || !strings.Contains(out, "1 of 2 as expected") {
			t.Errorf("expected only first line to fail for %q: %v\n%s", q, err, out)
		}
	}
}
