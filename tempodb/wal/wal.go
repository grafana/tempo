package wal

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/backend/local"
	"github.com/grafana/tempo/v3/tempodb/encoding"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/grafana/tempo/v3/tempodb/encoding/unsupported"
)

const (
	completedDir = "completed"
	blocksDir    = "blocks"
)

type WAL struct {
	c *Config
	l *local.Backend
}

type Config struct {
	Filepath       string        `yaml:"path"`
	IngestionSlack time.Duration `yaml:"ingestion_time_range_slack"`
	Version        string        `yaml:"-"`
}

func (c *Config) RegisterFlags(*flag.FlagSet) {
	c.IngestionSlack = 2 * time.Minute
}

func (c *Config) Validate() error {
	if _, err := encoding.FromVersionForWrites(c.Version); err != nil {
		return fmt.Errorf("failed to validate block version %s: %w", c.Version, err)
	}

	return nil
}

func New(c *Config) (*WAL, error) {
	if c.Filepath == "" {
		return nil, fmt.Errorf("please provide a path for the WAL")
	}

	// make folder
	err := os.MkdirAll(c.Filepath, 0o700)
	if err != nil {
		return nil, err
	}

	// Setup local backend in /blocks/
	blocksFolderPath := filepath.Join(c.Filepath, blocksDir)
	err = os.MkdirAll(blocksFolderPath, 0o700)
	if err != nil {
		return nil, err
	}

	l, err := local.NewBackend(&local.Config{
		Path: blocksFolderPath,
	})
	if err != nil {
		return nil, err
	}

	return &WAL{
		c: c,
		l: l,
	}, nil
}

// RescanBlocks returns a slice of append blocks from the wal folder
func (w *WAL) RescanBlocks(additionalStartSlack time.Duration, log log.Logger) ([]common.WALBlock, error) {
	files, err := os.ReadDir(w.c.Filepath)
	if err != nil {
		return nil, err
	}

	// For wal ownership, add Unsupported to the list at the end.
	// It will catch any removed preview encodings.
	encodings := append(encoding.AllEncodings(), unsupported.Encoding{})

	blocks := make([]common.WALBlock, 0, len(files))
	for _, f := range files {
		// New creates this folder for the local backend. It holds no WAL block.
		if f.Name() == blocksDir {
			continue
		}

		// find owner
		var owner encoding.VersionedEncoding
		for _, e := range encodings {
			if e.OwnsWALBlock(f) {
				owner = e
				break
			}
		}

		if owner == nil {
			level.Warn(log).Log("msg", "unowned file entry ignored during wal replay", "file", f.Name(), "err", err)
			continue
		}

		start := time.Now()
		fileInfo, err := f.Info()
		if err != nil {
			return nil, err
		}

		level.Info(log).Log("msg", "beginning replay", "file", f.Name(), "size", fileInfo.Size())
		b, warning, err := owner.OpenWALBlock(f.Name(), w.c.Filepath, w.c.IngestionSlack, additionalStartSlack)

		remove := false
		if err != nil {
			// wal replay failed, clear and warn
			level.Warn(log).Log("msg", "failed to replay block. removing.", "file", f.Name(), "err", err)
			remove = true
		}

		if b != nil && b.DataLength() == 0 {
			level.Warn(log).Log("msg", "empty wal file. ignoring.", "file", f.Name(), "err", err)
			remove = true
		}

		if warning != nil {
			level.Warn(log).Log("msg", "received warning while replaying block. partial replay likely.", "file", f.Name(), "warning", warning, "length", b.DataLength())
		}

		if remove {
			err = os.RemoveAll(filepath.Join(w.c.Filepath, f.Name()))
			if err != nil {
				return nil, err
			}
			continue
		}

		level.Info(log).Log("msg", "replay complete", "file", f.Name(), "duration", time.Since(start))

		blocks = append(blocks, b)
	}

	return blocks, nil
}

func (w *WAL) NewBlock(meta *backend.BlockMeta, dataEncoding string) (common.WALBlock, error) {
	v, err := encoding.FromVersionForWrites(w.c.Version)
	if err != nil {
		return nil, err
	}
	return v.CreateWALBlock(meta, w.c.Filepath, dataEncoding, w.c.IngestionSlack)
}

func (w *WAL) GetFilepath() string {
	return w.c.Filepath
}

func (w *WAL) Clear() error {
	return os.RemoveAll(w.c.Filepath)
}

// ClearTombstonedBlocks removes WAL block dirs containing meta.deleted.json,
// left by a crash between Tombstone and Clear. Returns the count.
func (w *WAL) ClearTombstonedBlocks() (int, error) {
	entries, err := os.ReadDir(w.c.Filepath)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("read wal dir: %w", err)
	}
	cleared := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		marker := filepath.Join(w.c.Filepath, e.Name(), backend.DeletedMetaName)
		if _, err := os.Stat(marker); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return cleared, fmt.Errorf("stat marker %s: %w", marker, err)
		}
		dir := filepath.Join(w.c.Filepath, e.Name())
		if err := os.RemoveAll(dir); err != nil {
			return cleared, fmt.Errorf("remove tombstoned wal block %s: %w", dir, err)
		}
		cleared++
	}
	return cleared, nil
}

func (w *WAL) LocalBackend() *local.Backend {
	return w.l
}
