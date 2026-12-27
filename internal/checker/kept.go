package checker

import (
	"os"
	"slices"
	"sync"
)

// compiled is what a build phase's pod compiled: the entries of its build
// cache, as a tar stream in a file. A nil one is nothing.
type compiled struct {
	file *os.File
	size int64
	// commit and packages are the base that was compiled, and the packages whose
	// tests that was for.
	commit   string
	packages []string

	users int  // how many checks may still read the file
	gone  bool // it isn't kept any more, so the last of them closes it
}

// has says that everything that the tests of these packages need on a base is in c.
func (c *compiled) has(commit string, packages []string) bool {
	return c != nil && c.commit == commit && !slices.ContainsFunc(packages, func(p string) bool { return !slices.Contains(c.packages, p) })
}

// kept is what a build phase compiled last, for the checks that come after it: most of
// what their pods need is the same, whichever task they are for. Go takes what fits, since
// an entry goes by what it was made of, and compiles the rest. All of it is go's own work.
// No pod that ran any code of the repository, of a spec or of a hand-in added to it.
type kept struct {
	mu  sync.Mutex
	now *compiled
}

// take gives what is kept, or nothing. The caller may read it until it calls done.
func (k *kept) take() (c *compiled, done func()) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.use(k.now)
}

// keep keeps c in place of what was, and gives it to the caller as take does.
func (k *kept) keep(c *compiled) (_ *compiled, done func()) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.now.end()
	k.now = c
	return k.use(c)
}

// drop keeps nothing in place of c, if that is what is kept.
func (k *kept) drop(c *compiled) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.now == c {
		c.end()
		k.now = nil
	}
}

func (k *kept) use(c *compiled) (*compiled, func()) {
	if c == nil {
		return nil, func() {}
	}
	c.users++
	return c, sync.OnceFunc(func() {
		k.mu.Lock()
		defer k.mu.Unlock()
		c.users--
		c.close()
	})
}

// end says that nobody else gets c.
func (c *compiled) end() {
	if c != nil {
		c.gone = true
		c.close()
	}
}

// close closes the file once nobody needs it. It has no name any more, so that is its end.
func (c *compiled) close() {
	if c.gone && c.users == 0 {
		_ = c.file.Close()
	}
}
