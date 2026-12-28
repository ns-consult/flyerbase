package main

import (
	"bufio"
	"bytes"
	"crypto/md5" //nolint:gosec // the store's tag of a file, not security
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// folderTree is all that is in a directory of this computer and below it, by its name there: what is in a
// file, "a directory", or "a link to" with where it points.
func folderTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		name, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		switch {
		case e.IsDir():
			out[name] = "a directory"
		case e.Type()&fs.ModeSymlink != 0:
			to, err := os.Readlink(p)
			out[name] = "a link to " + to
			return err
		case e.Type().IsRegular():
			b, err := os.ReadFile(p)
			out[name] = string(b)
			return err
		default:
			out[name] = "something else"
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return out
}

// folderIs compares what is in a directory with the files that should be there, and nothing else but
// their folders.
func folderIs(t *testing.T, what, dir string, want map[string]string) {
	t.Helper()
	got := folderTree(t, dir)
	all := maps.Clone(want)
	for name := range want {
		for d := filepath.Dir(name); d != "."; d = filepath.Dir(d) {
			all[d] = "a directory"
		}
	}
	for name, data := range all {
		if is, ok := got[name]; !ok || is != data {
			t.Errorf("%s: %q in %q has %.60q (there: %v), want %.60q", what, name, dir, is, ok, data)
		}
	}
	for name, data := range got {
		if _, ok := all[name]; !ok && data != "a directory" {
			t.Errorf("%s: %q in %q is there with %.60q, want nothing of the kind", what, name, dir, data)
		}
	}
}

// folderSays wants these lines, in any order, and then the last one.
func folderSays(t *testing.T, what, out, last string, lines ...string) {
	t.Helper()
	got := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if !strings.HasSuffix(out, "\n") || got[len(got)-1] != last {
		t.Errorf("%s: the last line is %q, want %q and a line break", what, got[len(got)-1], last)
	}
	got = got[:len(got)-1]
	slices.Sort(got)
	slices.Sort(lines)
	if !slices.Equal(got, lines) {
		t.Errorf("%s: it prints\n%.3000s\nwant\n%.3000s", what, strings.Join(got, "\n"), strings.Join(lines, "\n"))
	}
}

// folderNamed wants a line that says why NAME isn't saved, with the words, and gives the lines without it.
func folderNamed(t *testing.T, what, out, name string, words ...string) string {
	t.Helper()
	var others []string
	found := 0
	for _, line := range strings.SplitAfter(out, "\n") {
		why, ok := strings.CutPrefix(line, name+"\tnot saved: ")
		if !ok {
			others = append(others, line)
			continue
		}
		found++
		for _, word := range words {
			if !strings.Contains(why, word) {
				t.Errorf("%s: of %q it says %q, want %q in it", what, name, why, word)
			}
		}
		if strings.TrimSpace(why) == "" {
			t.Errorf("%s: it doesn't say why %q isn't saved", what, name)
		}
	}
	if found != 1 {
		t.Errorf("%s: %d lines say that %q isn't saved, want one:\n%.3000s", what, found, name, out)
	}
	return strings.Join(others, "")
}

func folderSaved(n int, bytes int, there, not int) string {
	return fmt.Sprintf("%d saved (%d bytes), %d there already, %d not saved", n, bytes, there, not)
}

// partly runs the command where some files can't be saved, and wants the error that counts them.
func (w *filesWorld) partly(what string, not, all int, args ...string) string {
	w.t.Helper()
	out, err := w.ask(args...)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%d of %d", not, all)) {
		w.t.Errorf("%s: the error is %v, want one with \"%d of %d\"", what, err, not, all)
	}
	return out
}

// tagged has the store answer as an S3 store does: with a tag, and 304 if the client has that already. The tag
// is the MD5, or in parts something else that ends in how many parts there were. It counts the bytes that go out.
func (w *filesWorld) tagged(parts bool) *atomic.Int64 {
	sent := new(atomic.Int64)
	w.storeInstead(func(rw http.ResponseWriter, r *http.Request, o filesObject) bool {
		sum := md5.Sum(o.data) //nolint:gosec // see import
		tag := `"` + hex.EncodeToString(sum[:]) + `"`
		if parts {
			sum = md5.Sum(sum[:]) //nolint:gosec // see import
			tag = `"` + hex.EncodeToString(sum[:]) + `-2"`
		}
		rw.Header().Set("ETag", tag)
		if r.Header.Get("If-None-Match") == tag {
			rw.WriteHeader(http.StatusNotModified)
			return true
		}
		rw.Header().Set("Content-Length", fmt.Sprint(len(o.data)))
		for data := range slices.Chunk(o.data, 64<<10) {
			n, err := rw.Write(data)
			sent.Add(int64(n))
			if err != nil {
				break
			}
		}
		return true
	})
	return sent
}

// A folder is saved with the folders in it, and nothing else of the bucket.
func TestSaveFolder(t *testing.T) {
	w := newFilesWorld(t)
	home := filesDir(t)
	top, odd := filesWord("top"), filesOddest()
	want := map[string]string{}
	bytes := 0
	add := func(name string, n int) {
		data := filesBytes(n)
		w.add(top+"/"+name, data, "text/plain")
		want[name] = string(data)
		bytes += n
	}
	add(filesWord("a")+".png", 1000)
	add("empty", 0)
	add("2026/"+filesWord("b"), 50)
	add("2026/05/06/"+filesWord("c")+" d", 1<<20)
	add("2026-05/x", 7)
	add(odd, 60)
	add(odd+"/"+odd, 61)
	delete(want, odd) // a folder has the name
	bytes -= 60
	add("%2e%2e/%2F", 10)
	add(".hidden/.x", 11)
	add("-overwrite", 12)
	add("mine/x", 13)
	for _, name := range []string{top, top + "x/a", top + "-/a", "other/" + top + "/a", "x"} {
		w.add(name, []byte("not this"), "text/plain")
	}
	n := len(want)
	say := func(dir string) (lines []string) {
		for name, data := range want {
			lines = append(lines, fmt.Sprintf("%s\t%d bytes", filepath.Join(dir, name), len(data)))
		}
		return lines
	}
	for _, c := range []struct {
		folder, dir string // the arguments
		in          string // where it is then
	}{
		{top, "", top},
		{top + "/", filesWord("dir"), ""},
		{top, "./" + filesWord("dir") + "/" + filesWord("in") + "/", ""},
		{top + "/", filepath.Join(home, filesWord("full")), ""},
	} {
		args := []string{"get", w.bucket, c.folder}
		if c.dir != "" {
			args = append(args, c.dir)
			c.in = c.dir
		}
		flag := []string{"-recursive", "--recursive", "-recursive=true"}[rand.IntN(3)]
		args = slices.Insert(args, []int{1, 2, 3, len(args)}[rand.IntN(4)], flag)
		what := fmt.Sprintf("%q", args)
		out := w.partly(what, 1, n+1, args...)
		out = folderNamed(t, what, out, top+"/"+odd, "folder")
		folderSays(t, what, out, folderSaved(n, bytes, 0, 1), say(c.in)...)
		folderIs(t, what, c.in, want)
	}
	// A directory that is there already is one to save in.
	in := filesWord("there")
	if err := os.Mkdir(in, 0o755); err != nil {
		t.Fatal(err)
	}
	filesWrite(t, filepath.Join(in, "own"), []byte("own"))
	w.add("few/a/b", []byte("ab"), "text/plain")
	folderSays(t, "into a directory", w.fine("get", "-recursive", w.bucket, "few", in), folderSaved(1, 2, 0, 0), filepath.Join(in, "a", "b")+"\t2 bytes")
	folderIs(t, "into a directory", in, map[string]string{"own": "own", "a/b": "ab"})
	w.add("few/deep/er/c", []byte("c"), "text/plain")
	folderSays(t, "without a directory", w.fine("get", "-recursive", w.bucket, "few/deep"), folderSaved(1, 1, 0, 0), "deep/er/c\t1 bytes")
	// And so are this one and one that a link stands for.
	folderSays(t, "into .", w.fine("get", "-recursive", w.bucket, "few/a", "."), folderSaved(1, 2, 0, 0), "b\t2 bytes")
	if b, err := os.ReadFile("b"); err != nil || string(b) != "ab" {
		t.Errorf("into .: b has %q, %v", b, err)
	}
	if err := os.Symlink(in, "link"); err != nil {
		t.Fatal(err)
	}
	w.fine("get", "-recursive", w.bucket, "few/a", "link")
	folderIs(t, "into a link to a directory", in, map[string]string{"own": "own", "a/b": "ab", "b": "ab"})
	// Files and folders can be read by whom the computer lets, as other new files.
	f, err := os.OpenFile("new", os.O_CREATE|os.O_WRONLY, 0o666)
	if err := errors.Join(err, f.Close(), os.Mkdir("newdir", 0o777)); err != nil {
		t.Fatal(err)
	}
	for name, like := range map[string]string{filepath.Join(in, "a", "b"): "new", top: "newdir", filepath.Join(top, "2026"): "newdir"} {
		is, errIs := os.Stat(name)
		other, errOther := os.Stat(like)
		if err := errors.Join(errIs, errOther); err != nil {
			t.Fatal(err)
		}
		if is.Mode() != other.Mode() {
			t.Errorf("%s has the mode %v, want %v, as another new one", name, is.Mode(), other.Mode())
		}
	}
}

// The bucket itself is a folder too.
func TestSaveFolderBucket(t *testing.T) {
	w := newFilesWorld(t)
	filesDir(t)
	want := map[string]string{"a": "1", "b/c": "23", "b/d/e": "456"}
	for name, data := range want {
		w.add(name, []byte(data), "text/plain")
	}
	w.store.set(newFilesBucket(w)+"/f", filesObject{data: []byte("other")})
	for _, folder := range []string{"/", ""} {
		dir := filesWord("all")
		folderSays(t, "the bucket", w.fine("get", "-recursive", w.bucket, folder, dir), folderSaved(3, 6, 0, 0),
			dir+"/a\t1 bytes", dir+"/b/c\t2 bytes", dir+"/b/d/e\t3 bytes")
		folderIs(t, "the bucket", dir, want)
	}
	w.fine("get", "-recursive", w.bucket, "/")
	folderIs(t, "the bucket, without a directory", w.bucket, want)
}

// However many files and folders there are, all of them are saved: more than a page has, and in pages
// that end early.
func TestSaveFolderMany(t *testing.T) {
	w := newFilesWorld(t)
	filesDir(t)
	want, bytes := map[string]string{}, 0
	add := func(name string) {
		data := filesWord(name)
		w.add("many/"+name, []byte(data), "text/plain")
		want[name] = data
		bytes += len(data)
	}
	for i := range 2100 {
		add(fmt.Sprintf("f%04d", i))
	}
	for i := range 1100 {
		add(fmt.Sprintf("d%04d/x", i))
	}
	deep := strings.Repeat("d/", 60) + "x"
	add(deep)
	out := w.fine("get", "-recursive", w.bucket, "many", "in")
	if lines := strings.Split(out, "\n"); len(lines) != len(want)+2 || lines[len(want)] != folderSaved(len(want), bytes, 0, 0) {
		t.Errorf("it prints %d lines, the last %q, want one for each of %d files and %q", len(lines)-1, lines[max(0, len(lines)-2)], len(want), folderSaved(len(want), bytes, 0, 0))
	}
	folderIs(t, "many files", "in", want)

	// The API can give fewer files than were asked for, or none, and say that there are more.
	pages := []string{
		`{"files": [], "folders": [], "nextPageToken": "t1"}`,
		`{"files": [{"name": "few/a", "size": 1, "contentType": "x"}, {"name": "few/e", "size": 1, "contentType": "x"}], "folders": ["few/b"], "nextPageToken": "t2"}`,
		`{"files": [], "folders": [], "nextPageToken": "t3"}`,
		`{"files": [{"name": "few/b", "size": 1, "contentType": "x"}, {"name": "few/c", "size": 1, "contentType": "x"}], "folders": ["few/e"]}`,
	}
	for _, name := range []string{"few/a", "few/b", "few/c", "few/b/x", "few/e", "few/e/y"} {
		w.add(name, []byte(name[len(name)-1:]), "x")
	}
	w.instead(func(rw http.ResponseWriter, r *http.Request) bool {
		if q := r.URL.Query(); strings.HasSuffix(r.URL.Path, "/objects") && strings.Trim(q.Get("folder"), "/") == "few" {
			at := map[string]int{"": 0, "t1": 1, "t2": 2, "t3": 3}[q.Get("pageToken")]
			filesAnswer(rw, http.StatusOK, pages[at])
			return true
		}
		return false
	})
	out = w.partly("pages that end early", 2, 6, "get", "-recursive", w.bucket, "few")
	out = folderNamed(t, "pages that end early", out, "few/b", "folder")
	out = folderNamed(t, "pages that end early", out, "few/e", "folder")
	folderSays(t, "pages that end early", out, folderSaved(4, 4, 0, 2), "few/e/y\t1 bytes", "few/a\t1 bytes", "few/c\t1 bytes", "few/b/x\t1 bytes")
	folderIs(t, "pages that end early", "few", map[string]string{"a": "a", "c": "c", "b/x": "x", "e/y": "y"})
}

// What is there with the same content is skipped, and other content stays unless -overwrite is given.
func TestSaveFolderAgain(t *testing.T) {
	w := newFilesWorld(t)
	filesDir(t)
	want := map[string]string{}
	bytes := 0
	for _, name := range []string{"a", "b/c", "b/d", "e", "empty"} {
		data := filesBytes(100 + rand.IntN(100))
		switch name {
		case "empty":
			data = nil
		case "b/d":
			data = filesBytes(24 << 20) // more than a connection holds back
		}
		w.add("f/"+name, data, "text/plain")
		want[name] = string(data)
		bytes += len(data)
	}
	w.fine("get", "-recursive", w.bucket, "f")
	var there []string
	for name := range want {
		there = append(there, "f/"+name+"\tthere already")
	}
	// With a store that knows tags nothing is loaded again, and with another one nothing is written.
	stamp := func() map[string]string {
		at := map[string]string{}
		for name := range want {
			i, err := os.Lstat(filepath.Join("f", name))
			if err != nil {
				t.Fatal(err)
			}
			at[name] = fmt.Sprint(i.ModTime(), i.Sys().(*syscall.Stat_t).Ino)
		}
		return at
	}
	before := stamp()
	for what, flags := range map[string][]string{"again": nil, "again with -overwrite": {"-overwrite"}} {
		args := append([]string{"get", "-recursive", w.bucket, "f"}, flags...)
		w.storeInstead(nil)
		folderSays(t, what, w.fine(args...), folderSaved(0, 0, len(want), 0), there...)
		sent := w.tagged(false)
		folderSays(t, what+" with tags", w.fine(args...), folderSaved(0, 0, len(want), 0), there...)
		if n := sent.Load(); n > 16<<20 {
			t.Errorf("%s: %d of %d bytes are loaded again, though the store can tell that the files are the same", what, n, bytes)
		}
		w.tagged(true)
		folderSays(t, what+" with tags of files in parts", w.fine(args...), folderSaved(0, 0, len(want), 0), there...)
		if after := stamp(); !maps.Equal(before, after) {
			t.Errorf("%s: files that are the same were written again", what)
		}
		folderIs(t, what, "f", want)
	}

	// One is missing, one has other content of the same size and one of another. One is older in the bucket.
	for _, tags := range []string{"none", "MD5", "parts"} {
		w.storeInstead(nil)
		if tags != "none" {
			w.tagged(tags == "parts")
		}
		if err := os.Remove("f/a"); err != nil {
			t.Fatal(err)
		}
		size, other := []byte(want["b/c"]), append([]byte(want["e"]), 'x')
		size[rand.IntN(len(size))]++
		filesWrite(t, "f/b/c", size)
		filesWrite(t, "f/e", other)
		out := w.partly("other content", 2, 5, "get", "-recursive", w.bucket, "f/")
		out = folderNamed(t, "other content", out, "f/b/c", "f/b/c", "-overwrite")
		out = folderNamed(t, "other content", out, "f/e", "f/e", "-overwrite")
		folderSays(t, "other content", out, folderSaved(1, len(want["a"]), 2, 2), fmt.Sprintf("f/a\t%d bytes", len(want["a"])), "f/b/d\tthere already", "f/empty\tthere already")
		is := maps.Clone(want)
		is["b/c"], is["e"] = string(size), string(other)
		folderIs(t, "other content", "f", is)

		folderSays(t, "with -overwrite", w.fine("get", "-recursive", "-overwrite", w.bucket, "f/"), folderSaved(2, len(want["b/c"])+len(want["e"]), 3, 0),
			fmt.Sprintf("f/b/c\t%d bytes", len(want["b/c"])), fmt.Sprintf("f/e\t%d bytes", len(want["e"])), "f/a\tthere already", "f/b/d\tthere already", "f/empty\tthere already")
		folderIs(t, "with -overwrite", "f", want)
	}
	// One byte in a large file, whose size stays.
	w.tagged(false)
	large := []byte(want["b/d"])
	large[len(large)/2+rand.IntN(1<<20)]++
	filesWrite(t, "f/b/d", large)
	folderNamed(t, "a byte in a large file", w.partly("a byte in a large file", 1, 5, "get", "-recursive", w.bucket, "f"), "f/b/d", "-overwrite")
	folderSays(t, "a byte in a large file, with -overwrite", w.fine("get", "-recursive", "-overwrite", w.bucket, "f"), folderSaved(1, len(large), 4, 0),
		fmt.Sprintf("f/b/d\t%d bytes", len(large)), "f/a\tthere already", "f/b/c\tthere already", "f/e\tthere already", "f/empty\tthere already")
	folderIs(t, "a byte in a large file, with -overwrite", "f", want)
}

// What is there under the name and isn't a file, or isn't in the directory, is left alone.
func TestSaveFolderInTheWay(t *testing.T) {
	w := newFilesWorld(t)
	filesDir(t)
	elsewhere := t.TempDir()
	filesWrite(t, filepath.Join(elsewhere, "same"), []byte("data"))
	filesWrite(t, filepath.Join(elsewhere, "kept"), []byte("kept"))
	for _, name := range []string{"dir", "file/x", "link", "same", "nothing", "out/x", "out/kept", "out/deep/y", "up/x", "fine/z", "pipe", "real/out/x", "real/deep/out/y", "real/deep/ok"} {
		w.add("f/"+name, []byte("data"), "text/plain")
	}
	long := strings.Repeat("n", 256)
	w.add("f/"+long, []byte("data"), "text/plain")
	w.add("f/"+long+"/x", []byte("data"), "text/plain")
	w.add("f/"+strings.Repeat("ä", 127), []byte("data"), "text/plain")
	if err := errors.Join(os.MkdirAll("f/dir", 0o755), os.Symlink(filepath.Join(elsewhere, "kept"), "f/link"), os.Symlink(filepath.Join(elsewhere, "same"), "f/same"),
		os.Symlink(filepath.Join(elsewhere, "nothing"), "f/nothing"), os.Symlink(elsewhere, "f/out"), os.Symlink("..", "f/up"), syscall.Mkfifo("f/pipe", 0o600),
		os.MkdirAll("f/real/deep", 0o755), os.Symlink(elsewhere, "f/real/out"), os.Symlink("../../..", "f/real/deep/out")); err != nil {
		t.Fatal(err)
	}
	filesWrite(t, "f/file", []byte("own"))
	stays := folderTree(t, "f")
	for _, overwrite := range []bool{false, true} {
		what := fmt.Sprintf("with -overwrite=%v", overwrite)
		args := []string{"get", w.bucket, "f", "-recursive", fmt.Sprintf("-overwrite=%v", overwrite)}
		var saved []string
		not, there := []string{"dir", "file/x", "out/x", "out/kept", "out/deep/y", "up/x", "pipe", long, long + "/x", "real/out/x", "real/deep/out/y"}, []string{"fine/z", "real/deep/ok", strings.Repeat("ä", 127)}
		links := []string{"link", "same", "nothing"}
		if overwrite {
			saved = links
		} else {
			not, saved, there = append(not, links...), there, nil
		}
		out := w.partly(what, len(not), 17, args...)
		for _, name := range not {
			words := []string{}
			if slices.Contains(links, name) {
				words = []string{"f/" + name, "-overwrite"}
			}
			out = folderNamed(t, what, out, "f/"+name, words...)
		}
		var lines []string
		for _, name := range saved {
			lines = append(lines, "f/"+name+"\t4 bytes")
			stays[name] = "data"
		}
		for _, name := range there {
			lines = append(lines, "f/"+name+"\tthere already")
		}
		folderSays(t, what, out, folderSaved(len(saved), 4*len(saved), len(there), len(not)), lines...)
		folderIs(t, what, "f", stays)
		folderIs(t, "what links point to", elsewhere, map[string]string{"same": "data", "kept": "kept"})
		for _, name := range []string{"x", "y"} {
			if _, err := os.Lstat(name); err == nil {
				t.Errorf("%s: a link up leads out of the directory: %s is beside it", what, name)
			}
		}
	}

	// A file in the place of the directory itself.
	filesWrite(t, "own", []byte("own"))
	w.requests()
	w.refused([]string{"get", "-recursive", w.bucket, "f", "own"}, "own")
	w.refused([]string{"get", "-recursive", "-overwrite", w.bucket, "f", "own"}, "own")
	if n := len(w.requests()); n > 0 {
		t.Errorf("the API is asked %d times, though the directory can't be one", n)
	}
	if b, err := os.ReadFile("own"); err != nil || string(b) != "own" {
		t.Errorf("a file in the place of the directory has %q now, %v", b, err)
	}
}

// While a file is on its way it doesn't have its name. What happens to the directory meanwhile counts too.
func TestSaveFolderMeanwhile(t *testing.T) {
	w := newFilesWorld(t)
	filesDir(t)
	elsewhere := t.TempDir()
	data := filesBytes(300000)
	w.add("f/in/a", data, "text/plain")
	w.add("f/b", []byte("b"), "text/plain")
	// during runs what happens after half of f/in/a is out.
	during := func(do func()) {
		w.storeInstead(func(rw http.ResponseWriter, _ *http.Request, o filesObject) bool {
			if len(o.data) < 2 {
				return false
			}
			rw.Header().Set("Content-Length", fmt.Sprint(len(o.data)))
			_, _ = rw.Write(o.data[:len(o.data)/2])
			rw.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond) // the command has some of it now
			do()
			_, _ = rw.Write(o.data[len(o.data)/2:])
			return true
		})
	}
	reset := func() {
		if err := errors.Join(os.RemoveAll("f"), os.RemoveAll("moved")); err != nil {
			t.Fatal(err)
		}
	}
	during(func() {
		if _, err := os.Lstat("f/in/a"); err == nil {
			t.Error("a file has its name before it is whole")
		}
	})
	folderSays(t, "a slow file", w.fine("get", "-recursive", w.bucket, "f"), folderSaved(2, len(data)+1, 0, 0), fmt.Sprintf("f/in/a\t%d bytes", len(data)), "f/b\t1 bytes")
	folderIs(t, "a slow file", "f", map[string]string{"in/a": string(data), "b": "b"})

	// With -overwrite the old one stays until the new one is whole.
	filesWrite(t, "f/in/a", []byte("old"))
	during(func() {
		if b, err := os.ReadFile("f/in/a"); err != nil || string(b) != "old" {
			t.Errorf("before the new file is whole the old one has %.20q, %v", b, err)
		}
	})
	w.fine("get", "-recursive", "-overwrite", w.bucket, "f")
	folderIs(t, "a slow file over an old one", "f", map[string]string{"in/a": string(data), "b": "b"})

	// Somebody else makes a file with the name. It stays.
	reset()
	during(func() {
		if err := os.WriteFile("f/in/a", []byte("theirs"), 0o600); err != nil {
			t.Error(err)
		}
	})
	out := w.partly("a file that came meanwhile", 1, 2, "get", "-recursive", w.bucket, "f")
	folderNamed(t, "a file that came meanwhile", out, "f/in/a", "-overwrite")
	folderIs(t, "a file that came meanwhile", "f", map[string]string{"in/a": "theirs", "b": "b"})

	// The folder becomes a link that leads out before the file is loaded.
	for _, c := range [][2]string{{"f/in/a", "f/in"}, {"f/deep/er/a", "f/deep"}, {"f/deep/er/a", "f/deep/er"}, {"f/one/two/three/a", "f/one/two"}} {
		name, link := c[0], c[1]
		reset()
		w.store.mu.Lock()
		clear(w.store.objects)
		w.store.keys = nil
		w.store.mu.Unlock()
		w.add(name, data, "text/plain")
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		w.storeInstead(nil)
		w.instead(func(_ http.ResponseWriter, r *http.Request) bool {
			if r.URL.Query().Has("alt") {
				if err := os.Symlink(elsewhere, link); err != nil {
					t.Error(err)
				}
			}
			return false
		})
		out = w.partly("a link that came meanwhile", 1, 1, "get", "-recursive", w.bucket, "f")
		folderNamed(t, "a link that came meanwhile", out, name)
		if got := folderTree(t, elsewhere); len(got) > 0 {
			t.Errorf("a link that came meanwhile leads out, and these are there now: %q", filesNames(got))
		}
		w.instead(nil)
	}

	// Or while it is.
	for _, in := range []string{"f/in", "f/deep/er"} {
		w.store.mu.Lock()
		clear(w.store.objects)
		w.store.keys = nil
		w.store.mu.Unlock()
		w.add(in+"/a", data, "text/plain")
		w.add("f/b", []byte("b"), "text/plain")
		for _, overwrite := range []string{"-overwrite=false", "-overwrite"} {
			reset()
			during(func() {
				if err := errors.Join(os.Rename(in, "moved"), os.Symlink(elsewhere, in)); err != nil {
					t.Error(err)
				}
			})
			out = w.partly("a folder that became a link", 1, 2, "get", "-recursive", overwrite, w.bucket, "f")
			folderNamed(t, "a folder that became a link", out, in+"/a")
			folderIs(t, "a folder that became a link", elsewhere, nil)
			folderIs(t, "a folder that became a link", "f", map[string]string{"b": "b", strings.TrimPrefix(in, "f/"): "a link to " + elsewhere})
		}
	}
}

// Files that break off, are gone or are refused meanwhile are named, and the others are saved.
func TestSaveFolderSomeFail(t *testing.T) {
	w := newFilesWorld(t)
	filesDir(t)
	const n = 24
	want := map[string]string{}
	for i := range n {
		data := string(filesBytes(2000 + i))
		name := fmt.Sprintf("%d/%d", i%5, i)
		w.add("f/"+name, []byte(data), "text/plain")
		want[name] = data
	}
	// Marks that turn the direction of text around are printed as escapes, in both kinds of lines.
	want["\u202egnp"], want["\u202efdp"] = "turned", "round"
	w.add("f/\u202egnp", []byte("turned"), "text/plain")
	w.add("f/\u202efdp", []byte("round"), "text/plain")
	w.add("closed/x", []byte("secret"), "text/plain")
	signature := filesWord("signature")
	var mu sync.Mutex
	sick := map[string]string{"f/0/0": "breaks off", "f/1/6": "store", "f/2/12": "gone", "f/3/13": "refused", "f/4/14": "trouble", "f/2/2": "strange", "f/3/3": "elsewhere", "f/1/11": "nobody", "f/\u202efdp": "refused"}
	// One has other content by the time that it is loaded.
	want["4/4"] = string(filesBytes(3333))
	what := func(name string) string {
		if name == "f/4/4" {
			return "other"
		}
		mu.Lock()
		defer mu.Unlock()
		return sick[name]
	}
	w.instead(func(rw http.ResponseWriter, r *http.Request) bool {
		_, name, _ := strings.Cut(r.URL.Path, "/objects/")
		switch what(name) {
		case "gone":
			w.store.mu.Lock()
			delete(w.store.objects, w.bucket+"/"+name)
			w.store.keys = nil
			w.store.mu.Unlock()
			return false
		case "other": // it has other content by now
			w.add(name, []byte(want["4/4"]), "text/plain")
			return false
		case "refused":
			filesAnswer(rw, http.StatusForbidden, `{"error": "permission denied"}`)
		case "trouble":
			filesAnswer(rw, http.StatusInternalServerError, `{"error": "internal\u001b[31m error `+w.token+`"}`)
		case "strange":
			filesAnswer(rw, http.StatusOK, `<html>`)
		case "elsewhere":
			filesAnswer(rw, http.StatusOK, `{"url": "file:///etc/hostname"}`)
		case "nobody": // the store isn't there
			filesAnswer(rw, http.StatusOK, `{"url": "http://127.0.0.1:1/bucket/object?X-Amz-Signature=`+signature+`"}`)
		default:
			return false
		}
		return true
	})
	w.storeInstead(func(rw http.ResponseWriter, _ *http.Request, o filesObject) bool {
		switch string(o.data) {
		case want["0/0"]:
			if what("f/0/0") == "" {
				return false
			}
			rw.Header().Set("Content-Length", fmt.Sprint(len(o.data)))
			_, _ = rw.Write(o.data[:len(o.data)/2])
			return true
		case want["1/1"], want["1/6"]:
			if what("f/1/6") == "" || string(o.data) == want["1/1"] {
				return false
			}
			http.Error(rw, "<Error>slow down</Error>", http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	out := w.partly("some fail", len(sick), n+2, "get", "-recursive", w.bucket, "f")
	if strings.ContainsAny(out, "\x1b\u202e") {
		t.Errorf("it prints a control character: %q", out)
	}
	if strings.Contains(out, signature) || strings.Contains(out, w.token) {
		t.Errorf("it prints a token or the signature of an address: %s", out)
	}
	is, bytes := maps.Clone(want), 0
	for name, why := range sick {
		out = folderNamed(t, "some fail", out, onOneLine(name), map[string]string{"breaks off": "", "store": "503", "gone": "not exist", "refused": "may not read", "trouble": "internal"}[why])
		delete(is, strings.TrimPrefix(name, "f/"))
	}
	var lines []string
	for name, data := range is {
		lines = append(lines, fmt.Sprintf("f/%s\t%d bytes", onOneLine(name), len(data)))
		bytes += len(data)
	}
	folderSays(t, "some fail", out, folderSaved(len(is), bytes, 0, len(sick)), lines...)
	folderIs(t, "some fail", "f", is)

	// Once that is over, the next run saves the rest.
	mu.Lock()
	sick = nil
	mu.Unlock()
	delete(want, "2/12")
	out = w.fine("get", "-recursive", w.bucket, "f")
	if last := folderSaved(8, len("round")+len(want["1/11"])+len(want["0/0"])+len(want["1/6"])+len(want["3/13"])+len(want["4/14"])+len(want["2/2"])+len(want["3/3"]), n+2-9, 0); !strings.HasSuffix(out, "\n"+last+"\n") {
		t.Errorf("the next run ends with %q, want %q", out[strings.LastIndex(strings.TrimSpace(out), "\n")+1:], last)
	}
	folderIs(t, "the next run", "f", want)
	// Its rules never let the command hear of it.
	folderSays(t, "a folder that is closed", w.fine("get", "-recursive", w.bucket, "closed"), "nothing is there that you may read")
}

// An empty folder, a missing one and the name of a file: nothing is there, and nothing is made here.
func TestSaveFolderEmpty(t *testing.T) {
	w := newFilesWorld(t)
	dir := filesDir(t)
	w.add("a/b", []byte("b"), "text/plain")
	for _, folder := range []string{filesWord("no"), "a/b", "a/b/", "a/c/", filesOddest()} {
		for _, args := range [][]string{{"get", "-recursive", w.bucket, folder}, {"get", "-recursive", w.bucket, folder, "new/dir"}} {
			if out := w.fine(args...); out != "nothing is there that you may read\n" {
				t.Errorf("flyerbase storage %q prints %q, want that nothing is there", args, out)
			}
		}
	}
	folderIs(t, "after nothing", dir, nil)
	if got := folderTree(t, dir); len(got) > 0 {
		t.Errorf("nothing was there, and these are here now: %q", filesNames(got))
	}
}

// A list that isn't one, and one that breaks off, are errors, and no name in it leads out of the directory.
func TestSaveFolderStrangeList(t *testing.T) {
	w := newFilesWorld(t)
	home := filesDir(t)
	w.add("f/a", []byte("a"), "text/plain")
	lists := func(do func(folder string) (int, string)) {
		w.instead(func(rw http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/objects") {
				filesAnswer(rw, http.StatusOK, `{"url": "`+w.store.address+`/`+"Zg"+`"}`)
				return true
			}
			status, body := do(strings.Trim(r.URL.Query().Get("folder"), "/"))
			filesAnswer(rw, status, body)
			return true
		})
	}
	name := func(v string) string { b, _ := json.Marshal(v); return string(b) }
	for _, bad := range []string{"../x", "f/../x", "f/../../x", "f/./x", "f//x", "f/", "f", "", "g/x", "/x", "f/a/b", "f/..", "x", home + "/x"} {
		for what, list := range map[string]string{
			"a file":   `{"files": [{"name": ` + name(bad) + `, "size": 1, "contentType": "x"}], "folders": []}`,
			"a folder": `{"files": [], "folders": [` + name(bad) + `]}`,
		} {
			if what == "a folder" && bad == "f/" {
				continue // f itself, tried as f
			}
			asked := 0
			lists(func(folder string) (int, string) {
				if asked++; asked > 20 { // a folder in itself has no end
					return http.StatusOK, `{"files": [], "folders": []}`
				}
				if folder != "f" {
					return http.StatusOK, `{"files": [{"name": ` + name(folder+"/y") + `, "size": 1, "contentType": "x"}], "folders": []}`
				}
				return http.StatusOK, list
			})
			w.refused([]string{"get", "-recursive", w.bucket, "f", "in/dir"}, "Storage API")
			if t.Failed() {
				t.Fatalf("that was with a list that has %s called %q", what, bad)
			}
		}
	}
	// The same further in, and for the whole bucket.
	for _, bad := range []string{"../x", "f/x", "f/../x", "f/b/../x", "f/b/../../../x", "f/b/./x", "f/b//x", "f/b/", "f/b", "f", "", "g/x", "/x", "f/b/c/d", "f/b/..", "x", home + "/x"} {
		for _, list := range []string{`{"files": [{"name": ` + name(bad) + `, "size": 1, "contentType": "x"}], "folders": []}`, `{"files": [], "folders": [` + name(bad) + `]}`} {
			if bad == "f/b/" && strings.HasPrefix(list, `{"files": [],`) {
				continue
			}
			asked := 0
			lists(func(folder string) (int, string) {
				if asked++; asked > 20 {
					return http.StatusOK, `{"files": [], "folders": []}`
				}
				switch folder {
				case "f":
					return http.StatusOK, `{"files": [], "folders": ["f/b"]}`
				case "f/b":
					return http.StatusOK, list
				}
				return http.StatusOK, `{"files": [{"name": ` + name(folder+"/y") + `, "size": 1, "contentType": "x"}], "folders": []}`
			})
			if out, err := w.ask("get", "-recursive", w.bucket, "f", "in/dir"); err == nil || !strings.Contains(err.Error(), "Storage API") {
				t.Fatalf("the list of f/b is %s: %v, want an error with \"Storage API\", and that said:\n%s", list, err, out)
			}
		}
	}
	for _, bad := range []string{"../x", "a/x", "/x", "", ".", "..", home + "/x", "./x"} {
		for _, list := range []string{`{"files": [{"name": ` + name(bad) + `, "size": 1, "contentType": "x"}], "folders": []}`, `{"files": [], "folders": [` + name(bad) + `]}`} {
			asked := 0
			lists(func(folder string) (int, string) {
				if asked++; asked > 20 {
					return http.StatusOK, `{"files": [], "folders": []}`
				}
				if folder != "" || asked > 1 && bad == "" {
					return http.StatusOK, `{"files": [{"name": ` + name(folder+"/y") + `, "size": 1, "contentType": "x"}], "folders": []}`
				}
				return http.StatusOK, list
			})
			w.refused([]string{"get", "-recursive", w.bucket, "/", "in/dir"}, "Storage API")
			if t.Failed() {
				t.Fatalf("that was with the list %s of the whole bucket", list)
			}
		}
	}
	for p, data := range folderTree(t, home) {
		if data != "a directory" {
			t.Errorf("after lists with strange names %q is here with %q", p, data)
		}
	}
	for what, answer := range map[string]struct {
		status int
		body   string
		word   string
	}{
		"no JSON":        {200, `<html>`, "Storage API"},
		"nothing in it":  {200, `{}`, "Storage API"},
		"no size":        {200, `{"files": [{"name": "f/a"}], "folders": []}`, "Storage API"},
		"the same token": {200, `{"files": [], "folders": [], "nextPageToken": "t"}`, "Storage API"},
		"not allowed":    {403, `{"error": "permission denied"}`, "may not read"},
		"a bad token":    {401, `{"error": "invalid token"}`, "invalid token"},
		"trouble":        {500, `{"error": "internal error"}`, "internal error"},
	} {
		lists(func(string) (int, string) { return answer.status, answer.body })
		w.refused([]string{"get", "-recursive", w.bucket, "f", what}, answer.word)
		if _, err := os.Lstat(what); err == nil {
			t.Errorf("the list has %s, and a directory was made", what)
		}
	}
	// A folder's list that fails later is an error too, whatever was saved before.
	w.add("f/b/c", []byte("c"), "text/plain")
	w.instead(func(rw http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/objects") && strings.Trim(r.URL.Query().Get("folder"), "/") == "f/b" {
			filesAnswer(rw, http.StatusInternalServerError, `{"error": "internal error"}`)
			return true
		}
		return false
	})
	if out, err := w.ask("get", "-recursive", w.bucket, "f", "later"); err == nil || !strings.Contains(out+err.Error(), "internal error") {
		t.Errorf("the list of a folder in it fails: %v, want an error, and that said:\n%s", err, out)
	}
	for p, data := range folderTree(t, "later") {
		if p == "a" && data != "a" || p != "a" && data != "a directory" {
			t.Errorf("the list of a folder in it fails, and %q is here with %q", p, data)
		}
	}
}

// What makes no sense is refused before anything is sent, and without the flag nothing is new.
func TestSaveFolderRefuses(t *testing.T) {
	w := newFilesWorld(t)
	dir := filesDir(t)
	w.add("f/a", []byte("a"), "text/plain")
	w.requests()
	for _, c := range []struct {
		args  []string
		words []string
	}{
		{[]string{"get", "-recursive"}, nil},
		{[]string{"get", "-recursive", w.bucket}, nil},
		{[]string{"get", "-recursive", w.bucket, "f", "a", "b"}, nil},
		{[]string{"get", "-recursive", "", "f"}, []string{"bucket"}},
		{[]string{"get", "-recursive", w.bucket, "f/../g"}, []string{"f/../g"}},
		{[]string{"get", "-recursive", w.bucket, ".."}, []string{".."}},
		{[]string{"get", "-recursive", w.bucket, "/f"}, []string{"/f"}},
		{[]string{"get", "-recursive", w.bucket, "f//"}, []string{"f//"}},
		{[]string{"get", "-recursive", "-type", "a/b", w.bucket, "f"}, []string{"-type"}},
		{[]string{"list", "-recursive", w.bucket, "f"}, []string{"-recursive"}},
		{[]string{"put", "-recursive", w.bucket, "f", "f"}, []string{"-recursive"}},
		{[]string{"delete", "-recursive", w.bucket, "f"}, []string{"-recursive"}},
		{[]string{"import", "-recursive", w.bucket, "f"}, []string{"-recursive"}},
		{[]string{"get", "-recursive", w.bucket, "."}, []string{"."}},
		{[]string{"get", "-recursive", w.bucket, "./f"}, []string{"./f"}},
		{[]string{"get", "-recursive", w.bucket, "f/./g"}, []string{"f/./g"}},
		{[]string{"get", w.bucket, "f/"}, []string{"f/"}},
		{[]string{"get", w.bucket, "/"}, []string{"/"}},
		{[]string{"get", w.bucket, ""}, nil},
		{[]string{"get", "-recursive=false", w.bucket, "f/"}, []string{"f/"}},
	} {
		w.refused(c.args, c.words...)
	}
	if n := len(w.requests()); n > 0 {
		t.Errorf("the API is asked %d times, want not at all", n)
	}
	w.refused([]string{"get", w.bucket, "f"}, "f", "not exist")
	if got := folderTree(t, dir); len(got) > 0 {
		t.Errorf("nothing was saved, and these are here: %q", filesNames(got))
	}
	if out := w.fine("get", w.bucket, "f/a"); out != "a\t1 bytes\n" {
		t.Errorf("get of one file prints %q", out)
	}
	if out := w.fine("get", "-recursive=false", w.bucket, "f/a", "b"); out != "b\t1 bytes\n" {
		t.Errorf("get of one file with -recursive=false prints %q", out)
	}
	w.refused([]string{"get", w.bucket, "f/a"}, "-overwrite")
	filesWrite(t, "a", []byte("old"))
	if out := w.fine("get", "-overwrite", w.bucket, "f/a"); out != "a\t1 bytes\n" || folderTree(t, dir)["a"] != "a" {
		t.Errorf("get -overwrite of one file prints %q, and it has %q", out, folderTree(t, dir)["a"])
	}

	broken := errors.New("no more room")
	t.Setenv("FLYERBASE_STORAGE_URL", w.url)
	t.Setenv("FLYERBASE_TOKEN", w.token)
	if err := storageCmd([]string{"get", "-recursive", w.bucket, "f"}, folderBroken{broken}, nil, nil); err == nil || !strings.Contains(err.Error(), broken.Error()) {
		t.Errorf("an output that can't be written to: %v, want an error that says so", err)
	}
}

type folderBroken struct{ err error }

func (b folderBroken) Write([]byte) (int, error) { return 0, b.err }

// The program stops on Ctrl-C without a half file, exits with 1 if a file isn't saved, and goes on when it is run again.
func TestSaveFolderProgram(t *testing.T) {
	w := newFilesWorld(t)
	dir := filesDir(t)
	want := map[string]string{"a": "a", "z": "z"}
	want["m/slow"] = string(filesBytes(400000))
	for name, data := range want {
		w.add("f/"+name, []byte(data), "text/plain")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program := func() *exec.Cmd {
		cmd := exec.Command(self, "storage", "get", w.bucket, "f/", "-recursive")
		cmd.Env = append(os.Environ(), lookAfterFilesEnv+"=1", "FLYERBASE_STORAGE_URL="+w.url, "FLYERBASE_TOKEN="+w.token, "GORACE=atexit_sleep_ms=0")
		return cmd
	}
	half, over := make(chan struct{}, 1), make(chan struct{})
	w.storeInstead(func(rw http.ResponseWriter, r *http.Request, o filesObject) bool {
		if len(o.data) < 2 {
			return false
		}
		rw.Header().Set("Content-Length", fmt.Sprint(len(o.data)))
		_, _ = rw.Write(o.data[:len(o.data)/2])
		rw.(http.Flusher).Flush()
		select {
		case half <- struct{}{}:
		default:
		}
		select {
		case <-over:
		case <-r.Context().Done():
		}
		return true
	})
	cmd := program()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	killed := time.AfterFunc(20*time.Second, func() { _ = cmd.Process.Kill() })
	defer killed.Stop()
	select {
	case <-half:
	case <-time.After(15 * time.Second):
		t.Error("the program didn't get to the slow file")
	}
	time.Sleep(50 * time.Millisecond)
	_ = cmd.Process.Signal(os.Interrupt)
	err = cmd.Wait()
	close(over)
	if e := (*exec.ExitError)(nil); !errors.As(err, &e) || e.ExitCode() != 1 {
		t.Errorf("after Ctrl-C the program ends with %v, want exit status 1: %s", err, &stderr)
	}
	for name, data := range folderTree(t, dir) {
		if name = strings.TrimPrefix(name, "f/"); data != "a directory" && data != want[name] {
			t.Errorf("after Ctrl-C %q is here with %d bytes", name, len(data))
		}
	}
	w.storeInstead(nil)
	out, err := program().Output()
	if err != nil {
		t.Errorf("the next run: %v", err)
	}
	lines := 0
	for s := bufio.NewScanner(bytes.NewReader(out)); s.Scan(); {
		lines++
	}
	if lines != len(want)+1 {
		t.Errorf("the next run prints %d lines, want %d:\n%s", lines, len(want)+1, out)
	}
	folderIs(t, "the next run", "f", want)
	filesWrite(t, "f/a", []byte("other"))
	out, err = program().Output()
	if e := (*exec.ExitError)(nil); !errors.As(err, &e) || e.ExitCode() != 1 || !strings.Contains(string(e.Stderr), "1 of 3") || !strings.HasSuffix(string(out), folderSaved(0, 0, 2, 1)+"\n") {
		t.Errorf("with a file that isn't saved the program ends with %v and prints %q", err, out)
	}
}

func TestSaveFolderDocs(t *testing.T) {
	docs, err := os.ReadFile(filepath.Join("..", "..", "docs", "storage.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(docs), "\n## From a terminal\n")
	section, _, _ = strings.Cut(section, "\n## ")
	for _, word := range []string{"-recursive", "-overwrite", "there already", "not saved"} {
		if !strings.Contains(section, word) {
			t.Errorf("docs/storage.md, under From a terminal, says nothing of %q", word)
		}
	}
	if !regexp.MustCompile(`flyerbase storage get .*-recursive`).MatchString(section) {
		t.Error("docs/storage.md, under From a terminal, doesn't show flyerbase storage get with -recursive")
	}
	if !strings.Contains(storageUsage, "-recursive") {
		t.Error("the help doesn't name -recursive")
	}
}

func TestSaveFolderDemo(t *testing.T) {
	w := newFilesWorld(t)
	filesDir(t)
	w.add("flyers/jazz.png", filesBytes(48213), "image/png")
	w.add("flyers/2026/fair.png", filesBytes(91120), "image/png")
	w.add("flyers/2026/05/market.txt", []byte("Saturday, 9 am\n"), "text/plain")
	run := func(args ...string) (string, error) {
		out, err := w.ask(args...)
		if testing.Verbose() {
			fmt.Println("$ flyerbase storage", strings.Join(args, " "))
			fmt.Print(out)
			if err != nil {
				fmt.Println("error:", err)
			}
		}
		return out, err
	}
	args := []string{"get", w.bucket, "flyers/", "./flyers", "-recursive"}
	out, err := run(args...)
	if err != nil || !strings.HasSuffix(out, folderSaved(3, 48213+91120+15, 0, 0)+"\n") {
		t.Errorf("the first run: %v\n%s", err, out)
	}
	if err := os.Remove("flyers/jazz.png"); err != nil {
		t.Fatal(err)
	}
	filesWrite(t, "flyers/2026/05/market.txt", []byte("my own notes\n"))
	if out, err = run(args...); err == nil || !strings.HasSuffix(out, folderSaved(1, 48213, 1, 1)+"\n") {
		t.Errorf("the second run: %v\n%s", err, out)
	}
	if out, err = run(append(args, "-overwrite")...); err != nil || !strings.HasSuffix(out, folderSaved(1, 15, 2, 0)+"\n") {
		t.Errorf("with -overwrite: %v\n%s", err, out)
	}
}
