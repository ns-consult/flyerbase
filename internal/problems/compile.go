package problems

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"
)

// Compile has go compile what the spec's tests need on the base, the locked tests with
// it, and vet it as go test does. None of that runs. So what go's build cache holds
// afterwards is go's own work, whatever the base and the locked tests say, and a check
// that starts off with it compiles only what its hand-in changes, if its checkout is
// at the same place (Work).
//
// Locked tests that don't build yet are no error: they may use what the base lacks.
func (c Checker) Compile(ctx context.Context, in SpecInput) error {
	if in.Spec.IsNode() {
		return errors.New("the tests of a Node package need nothing compiled before")
	}
	locked, _, err := in.Spec.lockedFiles()
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(c.TempDir, "flyerbase-compile-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	repo, rev := firstOf(in.Repo, "."), firstOf(in.Base, in.Spec.Spec.Base, "HEAD")
	base, err := c.commit(ctx, repo, rev)
	if err != nil {
		return fmt.Errorf("base %s: %w", rev, err)
	}
	c, genv, err := c.forSpec(in.Spec).goFor(ctx, repo, base, tmp)
	if err != nil {
		return err
	}
	work, done, err := c.checkout(ctx, repo, base, tmp)
	if err != nil {
		return err
	}
	defer done()
	pkgs := testPackages(in.Spec)
	if _, err := c.baseLoads(ctx, work, tmp, genv, pkgs); err != nil {
		return err
	}
	if err := writeLocked(work, in.Spec, locked); err != nil {
		return err
	}
	env, err := c.testEnv(genv, tmp)
	if err != nil {
		return err
	}
	bctx, cancel := context.WithTimeout(ctx, buildAllowance)
	defer cancel()
	cmd := exec.CommandContext(bctx, firstOf(c.Go, "go"), append([]string{"test", "-exec", "true", "-count=1"}, pkgs...)...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = work, env, 10*time.Second
	inGroup(cmd)
	err = cmd.Run()
	killGroup(cmd)
	var exit *exec.ExitError
	if bctx.Err() != nil {
		return fmt.Errorf("go test -exec true: %w", bctx.Err())
	}
	if err != nil && !errors.As(err, &exit) {
		return fmt.Errorf("go test -exec true: %w", err)
	}
	return nil
}
