package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

// keyMajorAttrIndexCmd generates the experimental vParquet5 key-major attribute index.
type keyMajorAttrIndexCmd struct {
	In          string `arg:"" help:"The input vParquet5 block directory or data.parquet file."`
	Out         string `short:"o" help:"Output index path. Defaults to attribute.index in the block directory."`
	Mode        string `help:"Index format variant: owner-major, rg-bitset, or inverted." enum:"owner-major,rg-bitset,inverted" default:"owner-major"`
	FlushBudget string `help:"Approximate buffered bytes per scope before flushing at a row-group boundary (owner-major mode)." default:"256MiB"`
	Force       bool   `help:"Overwrite an existing output index."`
}

func (cmd *keyMajorAttrIndexCmd) Run(_ *globalOptions) error {
	cmd.In = getPathToBlockDir(cmd.In)
	flushBudget, err := humanize.ParseBytes(cmd.FlushBudget)
	if err != nil {
		return fmt.Errorf("parsing flush budget: %w", err)
	}
	if flushBudget > uint64(^uint(0)>>1) {
		return errors.New("flush budget exceeds platform limits")
	}

	meta, err := readBlockMeta(cmd.In)
	if err != nil {
		return fmt.Errorf("reading block metadata: %w", err)
	}
	if meta.Version != vparquet5.VersionString {
		return fmt.Errorf("key-major attribute index requires %s, got %s", vparquet5.VersionString, meta.Version)
	}

	input, pf, err := openParquetFile(cmd.In)
	if err != nil {
		return fmt.Errorf("opening parquet block: %w", err)
	}
	defer input.Close()

	footerHash, err := hashParquetFooter(input, meta.Size_, meta.FooterSize)
	if err != nil {
		return fmt.Errorf("hashing parquet footer: %w", err)
	}

	outputPath := cmd.Out
	if outputPath == "" {
		outputPath = filepath.Join(cmd.In, vparquet5.AttributeIndexFileName)
	}
	if !cmd.Force {
		if _, err := os.Stat(outputPath); err == nil {
			return fmt.Errorf("output %s already exists; use --force to replace it", outputPath)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("checking output path: %w", err)
		}
	}

	output, err := os.CreateTemp(filepath.Dir(outputPath), ".attribute.index-*")
	if err != nil {
		return fmt.Errorf("creating temporary attribute index: %w", err)
	}
	temporaryPath := output.Name()
	defer func() {
		_ = output.Close()
		_ = os.Remove(temporaryPath)
	}()

	fmt.Printf("Generating %s attribute index from %s\n", cmd.Mode, filepath.Join(cmd.In, vparquet5.DataFileName))
	start := time.Now()
	stats, err := vparquet5.BuildAttributeIndexByMode(pf, meta, output, vparquet5.AttributeIndexMode(cmd.Mode), int(flushBudget), footerHash)
	if err != nil {
		return fmt.Errorf("building attribute index: %w", err)
	}
	elapsed := time.Since(start)
	if err := output.Sync(); err != nil {
		return fmt.Errorf("syncing attribute index: %w", err)
	}
	if err := output.Close(); err != nil {
		return fmt.Errorf("closing attribute index: %w", err)
	}
	if err := os.Rename(temporaryPath, outputPath); err != nil {
		return fmt.Errorf("publishing attribute index: %w", err)
	}

	pct := 0.0
	if meta.Size_ > 0 {
		pct = float64(stats.SizeBytes) / float64(meta.Size_) * 100
	}
	fmt.Printf("Successfully generated %s (%s) in %s\n", outputPath, cmd.Mode, elapsed.Round(time.Millisecond))
	fmt.Printf("Index size: %s (%.2f%% of data.parquet); directory: %s; dicts: %s; postings: %s; keys/runs: %d; skipped high-card: %d; skipped dense: %d\n",
		humanize.Bytes(stats.SizeBytes), pct, humanize.Bytes(stats.DirectoryBytes),
		humanize.Bytes(stats.DictionaryBytes), humanize.Bytes(stats.PostingBytes),
		stats.Keys, stats.SkippedHighCardKeys, stats.SkippedDenseValues)
	return nil
}

func hashParquetFooter(reader io.ReaderAt, dataSize uint64, footerSize uint32) ([32]byte, error) {
	var hash [32]byte
	if dataSize < uint64(footerSize)+8 {
		return hash, errors.New("parquet footer exceeds file size")
	}
	footerOffset := int64(dataSize - uint64(footerSize) - 8)
	hashBuilder := sha256.New()
	if _, err := io.Copy(hashBuilder, io.NewSectionReader(reader, footerOffset, int64(footerSize))); err != nil {
		return hash, err
	}
	copy(hash[:], hashBuilder.Sum(nil))
	return hash, nil
}
