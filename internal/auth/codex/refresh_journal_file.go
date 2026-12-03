package codex

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
)

// FileRefreshJournal keeps credential-equivalent receipts in a private directory under Dir.
type FileRefreshJournal struct{ Dir string }

func (j FileRefreshJournal) open(ctx context.Context, key string) (*os.Root, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if _, err := hex.DecodeString(key); len(key) != 64 || err != nil || strings.ToLower(key) != key {
		return nil, "", errors.New("invalid refresh journal key")
	}
	if !filepath.IsAbs(j.Dir) || filepath.Dir(filepath.Clean(j.Dir)) == filepath.Clean(j.Dir) {
		return nil, "", errors.New("refresh journal requires an absolute credential directory")
	}
	dir := filepath.Join(j.Dir, ".codex-refresh")
	root, err := util.OpenOrCreateDirectoryRoot(dir, 0o700)
	return root, dir, err
}

func (j FileRefreshJournal) RefreshClaim(ctx context.Context, key string) (bool, error) {
	root, dir, err := j.open(ctx, key)
	if err != nil {
		return false, classifyClaimFailure(err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.OpenFile(key, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, classifyClaimFailure(err)
	}
	err = util.SecurePrivateFile(file, false)
	if err == nil {
		_, err = io.WriteString(file, pendingRefreshReceipt)
	}
	if err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	// A crash must preserve the claim before any bytes can reach the issuer.
	for directory := dir; err == nil; directory = filepath.Dir(directory) {
		err = syncJournalDirectory(directory)
		if err == nil && filepath.Dir(directory) == directory {
			return true, nil
		}
	}
	if errRemove := root.Remove(key); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
		return false, errors.Join(err, errRemove)
	}
	if errSync := syncJournalDirectory(dir); errSync != nil {
		return false, errors.Join(err, errSync)
	}
	return false, &refreshPreSendError{Stage: "claim", Cause: err}
}

func classifyClaimFailure(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, os.ErrPermission) || errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrInvalid) ||
		isPlatformDefiniteClaimFailure(err) {
		return &refreshPreSendError{Stage: "claim", Cause: err}
	}
	return err
}

func (j FileRefreshJournal) RefreshRead(ctx context.Context, key string) ([]byte, error) {
	root, _, err := j.open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return readJournalSlot(root, key)
}

func readJournalSlot(root *os.Root, key string) ([]byte, error) {
	info, err := root.Lstat(key)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("refresh journal slot is not a private file")
	}
	file, err := root.Open(key)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) {
		return nil, errors.New("refresh journal slot changed during open")
	}
	const maxReceiptSize = 2 << 20
	raw, err := io.ReadAll(io.LimitReader(file, maxReceiptSize+1))
	if len(raw) > maxReceiptSize {
		return nil, errors.New("refresh journal receipt is too large")
	}
	return raw, err
}

func (j FileRefreshJournal) RefreshComplete(ctx context.Context, key string, receipt []byte) error {
	root, dir, err := j.open(ctx, key)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err = requirePendingRefresh(root, key); err != nil {
		return err
	}
	return auth.WriteTokenFileAtomic(filepath.Join(dir, key), receipt)
}

func (j FileRefreshJournal) RefreshRelease(ctx context.Context, key string) error {
	root, dir, err := j.open(ctx, key)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err = requirePendingRefresh(root, key); err != nil {
		return err
	}
	if err = root.Remove(key); err != nil {
		return err
	}
	return syncJournalDirectory(dir)
}

func requirePendingRefresh(root *os.Root, key string) error {
	raw, err := readJournalSlot(root, key)
	if err != nil {
		return err
	}
	if string(raw) != pendingRefreshReceipt {
		return errors.New("refresh journal no longer has a pending claim")
	}
	return nil
}

func syncJournalDirectory(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	file, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open refresh journal directory: %w", err)
	}
	return errors.Join(file.Sync(), file.Close())
}
