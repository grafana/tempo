package local

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/grafana/tempo/v3/pkg/util/atomicfs"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

type Backend struct {
	cfg *Config
}

var tracer = otel.Tracer("tempodb/backend/local")

var (
	_                backend.RawReader = (*Backend)(nil)
	_                backend.RawWriter = (*Backend)(nil)
	_                backend.Compactor = (*Backend)(nil)
	pathSeparatorStr                   = string(os.PathSeparator)
)

func NewBackend(cfg *Config) (*Backend, error) {
	err := os.MkdirAll(cfg.Path, 0o700)
	if err != nil {
		return nil, err
	}

	l := &Backend{
		cfg: cfg,
	}

	return l, nil
}

func New(cfg *Config) (backend.RawReader, backend.RawWriter, backend.Compactor, error) {
	l, err := NewBackend(cfg)
	return l, l, l, err
}

// Write implements backend.Writer. The object goes through a synced temporary file, so a
// crash leaves either no object or the whole of it, never an empty or truncated one. A block's
// meta is written after its data, so a meta that survives a crash implies its data did too.
func (rw *Backend) Write(ctx context.Context, name string, keypath backend.KeyPath, data io.Reader, _ int64, _ *backend.CacheInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := os.MkdirAll(rw.rootPath(keypath), 0o700); err != nil {
		return err
	}

	return atomicfs.CreateFile(rw.objectFileName(keypath, name), data)
}

// WriteAtomic writes via a temp file + os.Rename so concurrent writers to
// the same path never leave a partial or interleaved file on disk.
func (rw *Backend) WriteAtomic(ctx context.Context, name string, keypath backend.KeyPath, data io.Reader, _ int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	blockFolder := rw.rootPath(keypath)
	if err := os.MkdirAll(blockFolder, 0o700); err != nil {
		return err
	}

	finalName := rw.objectFileName(keypath, name)
	tmp, err := os.CreateTemp(blockFolder, "."+filepath.Base(name)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := io.Copy(tmp, data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, finalName); err != nil {
		return err
	}
	tmpName = ""
	return nil
}

// Append implements backend.Writer
func (rw *Backend) Append(ctx context.Context, name string, keypath backend.KeyPath, tracker backend.AppendTracker, buffer []byte) (backend.AppendTracker, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	_, span := tracer.Start(ctx, "local.Append", trace.WithAttributes(
		attribute.Int("len", len(buffer)),
	))
	defer span.End()

	var dst *os.File
	if tracker == nil {
		blockFolder := rw.rootPath(keypath)
		err := os.MkdirAll(blockFolder, 0o700)
		if err != nil {
			return nil, err
		}

		tracesFileName := rw.objectFileName(keypath, name)
		dst, err = os.Create(tracesFileName)
		if err != nil {
			return nil, err
		}
	} else {
		dst = tracker.(*os.File)
	}

	_, err := dst.Write(buffer)
	if err != nil {
		return nil, err
	}

	return dst, nil
}

// CloseAppend implements backend.Writer
func (rw *Backend) CloseAppend(ctx context.Context, tracker backend.AppendTracker) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if tracker == nil {
		return nil
	}

	// Sync before closing: the directory fsync that Write performs for the block's meta makes
	// this file's name durable, but not its contents.
	dst := tracker.(*os.File)
	return errors.Join(dst.Sync(), dst.Close())
}

func (rw *Backend) Delete(ctx context.Context, name string, keypath backend.KeyPath, _ *backend.CacheInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	path := rw.rootPath(append(keypath, name))
	return os.RemoveAll(path)
}

// List implements backend.Reader
func (rw *Backend) List(ctx context.Context, keypath backend.KeyPath) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	path := rw.rootPath(keypath)
	folders, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}

	objects := make([]string, 0, len(folders))
	for _, f := range folders {
		if !f.IsDir() {
			continue
		}
		objects = append(objects, f.Name())
	}

	return objects, nil
}

// ListBlocks implements backend.Reader
func (rw *Backend) ListBlocks(_ context.Context, tenant string) (metas []uuid.UUID, compactedMetas []uuid.UUID, noCompact []uuid.UUID, err error) {
	rootPath := rw.rootPath(backend.KeyPath{tenant})
	fff := os.DirFS(rootPath)
	err = fs.WalkDir(fff, ".", func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			if path != "." && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}

		tenantFilePath := filepath.Join(tenant, path)

		parts := strings.Split(tenantFilePath, pathSeparatorStr)
		// i.e: <tenantID/<blockID>/meta
		if len(parts) != 3 {
			return nil
		}

		if parts[2] != backend.MetaName && parts[2] != backend.CompactedMetaName && parts[2] != backend.NoCompactFileName {
			return nil
		}

		id, err := uuid.Parse(parts[1])
		if err != nil {
			return err
		}

		switch parts[2] {
		case backend.MetaName:
			metas = append(metas, id)
		case backend.CompactedMetaName:
			compactedMetas = append(compactedMetas, id)
		case backend.NoCompactFileName:
			noCompact = append(noCompact, id)
		}

		return nil
	})

	return
}

// Find implements backend.Reader
func (rw *Backend) Find(_ context.Context, keypath backend.KeyPath, f backend.FindFunc) (err error) {
	path := rw.rootPath(keypath)
	fff := os.DirFS(path)
	err = fs.WalkDir(fff, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return err
		}

		tenantFilePath := filepath.Join(filepath.Join(keypath...), path)
		opts := backend.FindMatch{
			Key:      tenantFilePath,
			Modified: info.ModTime(),
		}

		f(opts)

		return nil
	})

	return
}

// Read implements backend.Reader
func (rw *Backend) Read(ctx context.Context, name string, keypath backend.KeyPath, _ *backend.CacheInfo) (io.ReadCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, -1, err
	}

	filename := rw.objectFileName(keypath, name)

	f, err := os.OpenFile(filename, os.O_RDONLY, 0o600)
	if err != nil {
		return nil, -1, readError(err)
	}

	stat, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, -1, err
	}

	return f, stat.Size(), err
}

// ReadRange implements backend.Reader
func (rw *Backend) ReadRange(ctx context.Context, name string, keypath backend.KeyPath, offset uint64, buffer []byte, _ *backend.CacheInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	_, span := tracer.Start(ctx, "local.ReadRange", trace.WithAttributes(
		attribute.Int("len", len(buffer)),
		attribute.Int64("offset", int64(offset)),
	))
	defer span.End()

	filename := rw.objectFileName(keypath, name)

	f, err := os.OpenFile(filename, os.O_RDONLY, 0o600)
	if err != nil {
		return readError(err)
	}
	defer f.Close()

	_, err = f.ReadAt(buffer, int64(offset))
	if err != nil {
		return err
	}

	return nil
}

// Shutdown implements backend.Reader. It attempts to clear all tenants
// that do not have blocks.
func (rw *Backend) Shutdown() {
	ctx := context.Background()

	// Shutdown() doesn't return error so this is best effort
	tenants, err := rw.List(ctx, backend.KeyPath{})
	if err != nil {
		return
	}

	for _, tenant := range tenants {
		blocks, err := rw.List(ctx, backend.KeyPath{tenant})
		if err != nil {
			continue
		}

		if len(blocks) == 0 {
			_ = os.RemoveAll(rw.rootPath(backend.KeyPath{tenant}))
		}
	}
}

func (rw *Backend) objectFileName(keypath backend.KeyPath, name string) string {
	return filepath.Join(rw.rootPath(keypath), name)
}

func (rw *Backend) metaFileName(blockID uuid.UUID, tenantID string) string {
	return filepath.Join(rw.rootPath(backend.KeyPathForBlock(blockID, tenantID)), backend.MetaName)
}

func (rw *Backend) rootPath(keypath backend.KeyPath) string {
	return filepath.Join(rw.cfg.Path, filepath.Join(keypath...))
}

func readError(err error) error {
	if os.IsNotExist(err) {
		return backend.ErrDoesNotExist
	}

	return err
}
