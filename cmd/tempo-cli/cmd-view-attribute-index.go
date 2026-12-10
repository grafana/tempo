package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/grafana/tempo/v3/pkg/benchmark"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

type viewAttributeIndexCmd struct {
	Block string `arg:"" help:"path to the block directory, laid out as <bucket>/<tenant-id>/<block-id>"`
}

func (cmd *viewAttributeIndexCmd) Run(_ *globalOptions) error {
	ctx := context.Background()
	meta, reader, err := benchmark.LoadLocalBlock(ctx, cmd.Block)
	if err != nil {
		return err
	}
	stat, err := os.Stat(filepath.Join(cmd.Block, vparquet5.AttributeIndexFileName))
	if err != nil {
		return fmt.Errorf("reading attribute index object information: %w", err)
	}
	inspection, err := vparquet5.InspectAttributeIndex(ctx, reader, meta, uint64(stat.Size()))
	if err != nil {
		return fmt.Errorf("inspecting attribute index: %w", err)
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(inspection)
}
