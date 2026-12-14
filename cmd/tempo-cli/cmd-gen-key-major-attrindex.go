package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/dustin/go-humanize"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

// keyMajorAttrIndexCmd generates the experimental vParquet5 key-major attribute index.
type keyMajorAttrIndexCmd struct {
	In                  string `arg:"" help:"The input vParquet5 block directory or data.parquet file."`
	Out                 string `short:"o" help:"Output index path. Defaults to attribute.index in the block directory."`
	FlushBudget         string `help:"Approximate buffered bytes per scope before flushing at a row-group boundary." default:"256MiB"`
	Iterators           bool   `help:"Write owner-major iterator sections (owners, attrIdx, elemIdx, topology)." default:"true"`
	DictRGBitsets       bool   `help:"Write per-value row-group bitsets in multi-RG dictionaries and store dedicated columns as dictionary-only runs." default:"true"`
	SkipHighCardinality bool   `help:"Skip values/owners sections for high-cardinality runs so queries fall back to Parquet." default:"true"`
	Force               bool   `help:"Overwrite an existing output index."`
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

	fmt.Printf("Generating key-major attribute index from %s\n", filepath.Join(cmd.In, vparquet5.DataFileName))
	stats, err := vparquet5.BuildAttributeIndex(pf, meta, output, vparquet5.AttributeIndexBuildOptions{
		FlushBudgetBytes:        int(flushBudget),
		FooterHash:              footerHash,
		IncludeIterators:        cmd.Iterators,
		IncludeDictRGBitsets:    cmd.DictRGBitsets,
		SkipHighCardinalityRuns: cmd.SkipHighCardinality,
	})
	if err != nil {
		return fmt.Errorf("building attribute index: %w", err)
	}
	if err := output.Sync(); err != nil {
		return fmt.Errorf("syncing attribute index: %w", err)
	}
	if err := output.Close(); err != nil {
		return fmt.Errorf("closing attribute index: %w", err)
	}
	if err := os.Rename(temporaryPath, outputPath); err != nil {
		return fmt.Errorf("publishing attribute index: %w", err)
	}

	fmt.Printf("Successfully generated %s\n", outputPath)
	fmt.Printf("Index size: %s; directory: %s; entries: %d; runs: %d (skipped: %d); flushes: %d; row groups: %d\n",
		humanize.Bytes(stats.SizeBytes), humanize.Bytes(stats.DirectoryBytes), stats.Entries, stats.Runs, stats.SkippedRuns, stats.Flushes, stats.RowGroups)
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
