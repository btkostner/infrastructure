package projectcatalog

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"strings"
	"syscall"
)

const gitHead = "ref: refs/heads/main\n"

var (
	errConflict    = errors.New("catalog path or Git metadata conflicts")
	gitConfigQuote = strings.NewReplacer(`\`, `\\`, `"`, `\"`)
)

func gitConfig(source string) string {
	return "[core]\n\trepositoryformatversion = 0\n\tbare = false\n[remote \"origin\"]\n\turl = \"" + gitConfigQuote.Replace(source) + "\"\n"
}

func ensureRepository(ctx context.Context, base, rootID, config string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Lstat(base)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errConflict
	}
	mount, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer mount.Close()
	if err := verifyDirectory(mount, info); err != nil {
		return err
	}

	outer, err := ensureDirectory(ctx, mount, rootID)
	if err != nil {
		return err
	}
	defer outer.Close()
	worktree, err := ensureDirectory(ctx, outer, rootID)
	if err != nil {
		return err
	}
	defer worktree.Close()
	if present, err := verifyRepository(worktree, config); present || err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Git discovery must see either no .git or a complete repository. The helper
	// is the only writer; concurrent requests can publish only nonempty .git dirs.
	tmp := ".catalog-" + rand.Text()
	if err := worktree.Mkdir(tmp, 0o755); err != nil {
		return err
	}
	defer worktree.RemoveAll(tmp)
	if err := writeMetadata(worktree, tmp, config); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := worktree.Rename(tmp, ".git"); err != nil {
		if present, checkErr := verifyRepository(worktree, config); present || checkErr != nil {
			return checkErr
		}
		return err
	}
	return nil
}

func ensureDirectory(ctx context.Context, parent *os.Root, name string) (*os.Root, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := openDirectory(parent, name)
	if !errors.Is(err, os.ErrNotExist) {
		return dir, err
	}
	if err := parent.Mkdir(name, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	return openDirectory(parent, name)
}

func openDirectory(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errConflict
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if err := verifyDirectory(dir, info); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

func verifyDirectory(dir *os.Root, info os.FileInfo) error {
	actual, err := dir.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(info, actual) {
		return errConflict
	}
	return nil
}

func writeMetadata(worktree *os.Root, tmp, config string) error {
	git, err := openDirectory(worktree, tmp)
	if err != nil {
		return err
	}
	defer git.Close()
	for _, name := range []string{"objects", "refs"} {
		if err := git.Mkdir(name, 0o755); err != nil {
			return err
		}
	}
	if err := writeMetadataFile(git, "HEAD", gitHead); err != nil {
		return err
	}
	return writeMetadataFile(git, "config", config)
}

func writeMetadataFile(git *os.Root, name, content string) error {
	f, err := git.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func verifyRepository(worktree *os.Root, config string) (bool, error) {
	git, err := openDirectory(worktree, ".git")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer git.Close()

	// Accept only our metadata format. A foreign Git config can use includes or
	// multiple origin values; checking for a matching URL line is insufficient.
	if err := verifyMetadataFile(git, "config", config); err != nil {
		return true, err
	}
	if err := verifyMetadataFile(git, "HEAD", gitHead); err != nil {
		return true, err
	}
	for _, name := range []string{"objects", "refs"} {
		info, err := git.Lstat(name)
		if errors.Is(err, os.ErrNotExist) || err == nil && !info.IsDir() {
			return true, errConflict
		}
		if err != nil {
			return true, err
		}
	}
	return true, nil
}

func verifyMetadataFile(git *os.Root, name, expected string) error {
	// No symlink traversal and no blocking on an unexpected FIFO.
	f, err := git.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
		return errConflict
	}
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != int64(len(expected)) {
		return errConflict
	}
	actual, err := io.ReadAll(io.LimitReader(f, int64(len(expected))+1))
	if err != nil {
		return err
	}
	if string(actual) != expected {
		return errConflict
	}
	return nil
}
