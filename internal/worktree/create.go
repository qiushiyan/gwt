package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Resolution is how creation would obtain a branch: a local branch, the one
// remote branch of that name, several (ambiguous), or none (absent). It is
// not a merge verdict, which verdict.go owns.
type Resolution struct {
	Kind string   `json:"kind"`
	Refs []string `json:"refs,omitempty"`
}

func (v Resolution) String() string {
	return strings.Join(append([]string{v.Kind}, v.Refs...), " ")
}

func (r *Repo) resolve(ctx context.Context, branch string) (Resolution, error) {
	// Query failures must not masquerade as an absent branch.
	refs, err := git(ctx, r.dir, "for-each-ref", "--format=%(refname)", "refs/heads", "refs/remotes")
	if err != nil {
		return Resolution{}, err
	}
	v := Resolution{Kind: "absent"}
	for ref := range strings.SplitSeq(refs, "\n") {
		if ref == "refs/heads/"+branch {
			return Resolution{Kind: "local"}, nil
		}
		if !strings.HasPrefix(ref, "refs/remotes/") {
			continue
		}
		_, name, ok := strings.Cut(strings.TrimPrefix(ref, "refs/remotes/"), "/")
		if ok && name == branch {
			v.Refs = append(v.Refs, ref)
		}
	}
	switch len(v.Refs) {
	case 0:
	case 1:
		v.Kind = "remote"
	default:
		v.Kind = "ambiguous"
	}
	return v, nil
}

// Path computes placement without fetching, creating directories, or requiring
// a free slot. Callers use it to diagnose existing worktrees before creation.
func (r *Repo) Path(ctx context.Context, branch string) (string, error) {
	if branch == "" {
		return r.root, nil
	}
	if err := r.validate(ctx, branch); err != nil {
		return "", err
	}
	return filepath.Join(r.root, branch), nil
}

func (r *Repo) Resolve(ctx context.Context, branch string, fresh bool) (Resolution, error) {
	if err := r.validate(ctx, branch); err != nil {
		return Resolution{}, err
	}
	v, err := r.resolve(ctx, branch)
	if err != nil || v.Kind != "absent" || !fresh {
		return v, err
	}
	if !r.fetchStale() {
		return v, nil
	}
	remotes, err := git(ctx, r.dir, "remote")
	if err != nil {
		return Resolution{}, err
	}
	if remotes == "" {
		return v, nil
	}
	fmt.Fprintf(r.stderr, "gwt: no branch %q found; refreshing remote refs…\n", branch)
	fetchCtx, cancel := context.WithTimeout(ctx, r.config.Fetch.Timeout)
	defer cancel()
	// Refresh all configured remotes, including a newly added remote without
	// tracking refs yet, so ambiguous names cannot silently become new branches.
	// From the main checkout, so FETCH_HEAD lands where fetchStale reads it.
	if _, err := git(fetchCtx, r.main, "fetch", "--all", "--quiet"); err != nil {
		fmt.Fprintf(r.stderr, "gwt: fetch failed or timed out; using cached refs: %v\n", err)
	}
	return r.resolve(ctx, branch)
}

type CreateOptions struct {
	Branch, Base                              string
	ForceNew, NoCopy, NoFetch, NonInteractive bool
	Confirm                                   func(branch, base string) bool
}

type Result struct {
	Path     string   `json:"path"`
	Branch   string   `json:"branch"`
	Action   string   `json:"action"` // created | local | remote
	Base     string   `json:"base,omitempty"`
	Upstream string   `json:"upstream,omitempty"`
	Copied   int      `json:"copied"`
	Warnings []string `json:"warnings,omitempty"`
}

func (r *Repo) Create(ctx context.Context, o CreateOptions) (Result, error) {
	if err := r.validate(ctx, o.Branch); err != nil {
		return Result{}, err
	}
	dest := filepath.Join(r.root, o.Branch)
	if err := safeParents(r.root, filepath.Dir(dest)); err != nil {
		return Result{}, err
	}
	if err := freeSlot(dest); err != nil {
		return Result{}, err
	}
	v := Resolution{Kind: "absent"}
	var err error
	if !o.ForceNew {
		v, err = r.Resolve(ctx, o.Branch, !o.NoFetch)
	}
	if err != nil {
		return Result{}, err
	}
	if v.Kind == "ambiguous" {
		return Result{}, fmt.Errorf("%q exists on multiple remotes: %s; select one with git branch --track %s <remote>/%s, then retry", o.Branch, strings.Join(v.Refs, ", "), o.Branch, o.Branch)
	}
	result := Result{Path: dest, Branch: o.Branch, Action: v.Kind}
	args := []string{"worktree", "add"}
	switch v.Kind {
	case "local":
		fmt.Fprintf(r.stderr, "gwt: checking out existing local branch %q (base unused)\n", o.Branch)
		// -b would reject an existing branch; use its short name to attach HEAD.
		args = append(args, "--", dest, o.Branch)
	case "remote":
		result.Upstream = strings.TrimPrefix(v.Refs[0], "refs/remotes/")
		fmt.Fprintf(r.stderr, "gwt: checking out %q, tracking %s (base unused)\n", o.Branch, result.Upstream)
		args = append(args, "--track", "-b", o.Branch, "--", dest, v.Refs[0])
	default:
		base := o.Base
		if base == "" {
			base = r.config.Base
		}
		if base == "HEAD" && o.Base == "" {
			base, err = git(ctx, r.dir, "rev-parse", "--abbrev-ref", "HEAD")
			if err != nil {
				return Result{}, err
			}
			if !o.NonInteractive && (o.Confirm == nil || !o.Confirm(o.Branch, base)) {
				return Result{}, fmt.Errorf("aborted; pass a base or --non-interactive to create without confirmation")
			}
		}
		// Verify before creating directories; --end-of-options prevents a base
		// such as --help from being interpreted as a Git option.
		if _, err := git(ctx, r.dir, "rev-parse", "--verify", "--end-of-options", base+"^{commit}"); err != nil {
			return Result{}, err
		}
		result.Action, result.Base = "created", base
		fmt.Fprintf(r.stderr, "gwt: creating branch %q from %q\n", o.Branch, base)
		args = append(args, "--no-track", "-b", o.Branch, "--", dest, base)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return Result{}, err
	}
	if err := r.checkout(ctx, dest, args); err != nil {
		return Result{}, err
	}
	// Seeding is best-effort after creation. Report the existing worktree even
	// on a copy error, so callers don't retry a successful worktree add.
	if !o.NoCopy {
		result.Copied, result.Warnings = r.seed(ctx, dest)
	}
	for _, warning := range result.Warnings {
		fmt.Fprintln(r.stderr, "gwt: warning:", warning)
	}
	if result.Copied > 0 {
		fmt.Fprintf(r.stderr, "gwt: copied %d item(s) from main\n", result.Copied)
	}
	return result, nil
}

// checkout registers the new worktree and writes its files. In a checkout of
// at least cloneMinFiles on a volume that clones, the files that already hold
// what Git would write start as clones of a source checkout's (cow.go);
// anything that stops that leaves Git to write them, and only warns. A failed
// checkout removes the worktree again, keeping the branch, as plain
// `git worktree add` does.
func (r *Repo) checkout(ctx context.Context, dest string, args []string) error {
	if !cloneSupported || r.indexEntries() < cloneMinFiles {
		_, err := git(ctx, r.dir, append(r.parallelCheckout(ctx), args...)...)
		return err
	}
	phase := phases()
	// The same -c as plain creation, so Git's children (the branch it creates,
	// the reset, filters, hooks) see the same configuration it gives them.
	add := append(r.parallelCheckout(ctx), append([]string{"worktree", "add", "--no-checkout"}, args[2:]...)...)
	if _, err := git(ctx, r.dir, add...); err != nil {
		return err
	}
	phase("worktree add --no-checkout")
	commit, err := git(ctx, dest, "rev-parse", "--verify", "HEAD^{commit}")
	if err == nil {
		err = r.fill(ctx, dest, commit, phase)
		failed, ok := errors.AsType[checkoutFailed](err)
		if !ok {
			return err
		}
		err = failed.err
	}
	// Nothing in it is anyone's yet: remove the registration and the files.
	if _, rerr := git(ctx, r.dir, "worktree", "remove", "--force", "--force", dest); rerr != nil {
		if rerr := removeTree(dest); rerr != nil {
			err = fmt.Errorf("%w; and %s could not be removed: %v", err, dest, rerr)
		}
		git(ctx, r.dir, "worktree", "prune")
	}
	return err
}

// fill populates dest from clones where it can, then has Git write the rest.
func (r *Repo) fill(ctx context.Context, dest, commit string, phase func(string)) error {
	destGit, err := git(ctx, dest, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return checkoutFailed{err}
	}
	p, err := r.populate(ctx, dest, destGit, commit, phase)
	if _, ok := errors.AsType[checkoutFailed](err); ok {
		return err
	}
	if err != nil && !errors.Is(err, errCloneUnsupported) {
		fmt.Fprintf(r.stderr, "gwt: warning: cloning failed, checking out instead: %v\n", err)
	}
	err = r.finishCheckout(ctx, dest, destGit, commit, p)
	phase("checkout + hook")
	return err
}

// checkoutWorkers is how many processes write a new checkout when Git's
// configuration names no number. A fresh checkout of a large repository spends
// its time creating files, and Git writes them one at a time by default: eight
// workers took planlab's 55k-file checkout from about 7s to about 5s on a
// loaded laptop, where its full core count did no better.
const checkoutWorkers = "8"

// parallelCheckout is the Git option that writes the new checkout with
// checkoutWorkers processes, or nothing when checkout.workers is set anywhere
// Git reads it: a deliberate setting, such as 1 while diagnosing a checkout,
// wins over this default. Git checks out a tree below
// checkout.thresholdForParallelism (100 files) in one process regardless.
func (r *Repo) parallelCheckout(ctx context.Context) []string {
	set, err := git(ctx, r.dir, "config", "--default", "", "--get", "checkout.workers")
	if err != nil || set != "" {
		return nil
	}
	return []string{"-c", "checkout.workers=" + checkoutWorkers}
}

func freeSlot(dest string) error {
	info, err := os.Lstat(dest)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		entries, err := os.ReadDir(dest)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return nil
		}
	}
	return fmt.Errorf("path already exists: %s (nothing removed)", dest)
}

// A slash in a branch name creates parents. Refuse symlink parents so a path
// inside our root cannot silently place a checkout elsewhere.
func safeParents(root, dir string) error {
	for p := dir; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil && !info.IsDir() {
			return fmt.Errorf("parent is not a real directory: %s", p)
		}
		if p == root {
			return nil
		}
		if p == filepath.Dir(p) {
			return fmt.Errorf("path is outside root %s", root)
		}
	}
}
