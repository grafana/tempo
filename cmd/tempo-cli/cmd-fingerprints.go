package main

import (
	"bufio"
	"bytes"
	"cmp"
	"container/heap"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gogo/protobuf/jsonpb"
	"github.com/gogo/protobuf/proto"
	"github.com/parquet-go/parquet-go"

	"github.com/grafana/tempo/v3/pkg/model/trace"
	"github.com/grafana/tempo/v3/pkg/model/tracediff"
	pq "github.com/grafana/tempo/v3/pkg/parquetquery"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/tracefingerprint"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

const (
	maxSimilarLimit = 10_000
	// fingerprintScanBatch is how many rows a scan reads at a time. A row is a
	// trace ID and its fingerprint, about 100 bytes.
	fingerprintScanBatch = 1024
)

// fingerprintRow is the part of a vParquet5 row that holds a trace's
// fingerprint. Reading a block into it reads only these columns: parquet-go
// converts from the file's schema and skips the other column chunks.
type fingerprintRow struct {
	TraceID    []byte                    `parquet:""`
	Similarity vparquet5.TraceSimilarity `parquet:""`
}

// fingerprintBlock is a local vParquet5 block opened to read its fingerprints.
type fingerprintBlock struct {
	dir  string
	meta *backend.BlockMeta
	file *os.File
	// pf is opened with the file's own schema and without page indexes, so
	// projected reads only load the columns they ask for.
	pf *parquet.File
	// schema and readerOptions read full rows, with the columns meta
	// describes.
	schema        *parquet.Schema
	readerOptions []parquet.ReaderOption
}

// readFingerprintBlockMeta returns the directory and meta of the vParquet5
// block at path, a block directory or its data file.
func readFingerprintBlockMeta(path string) (string, *backend.BlockMeta, error) {
	dir := getPathToBlockDir(path)
	meta, err := readBlockMeta(dir)
	if err != nil {
		return "", nil, fmt.Errorf("reading block meta in %s: %w", dir, err)
	}
	if meta.Version != vparquet5.VersionString {
		return "", nil, fmt.Errorf("block %s is %s, fingerprints need %s", dir, meta.Version, vparquet5.VersionString)
	}
	return dir, meta, nil
}

// openFingerprintBlock opens the data file of the block in dir and checks
// that it has the columns meta describes. The caller must call close.
func openFingerprintBlock(dir string, meta *backend.BlockMeta) (*fingerprintBlock, error) {
	f, err := os.Open(filepath.Join(dir, vparquet5.DataFileName))
	if err != nil {
		return nil, err
	}
	stat, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	pf, err := parquet.OpenFile(f, stat.Size(), parquet.SkipPageIndex(true))
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("opening %s: %w", f.Name(), err)
	}
	schema, _, readerOptions := vparquet5.SchemaWithDynamicChanges(vparquet5.TraceSchemaConfig{DedicatedColumns: meta.DedicatedColumns, Options: meta.Options})
	version := fingerprintVersion(meta)
	unknownVersion := version != vparquet5.TraceSignatureVersionNone && version != vparquet5.TraceSignatureVersionV1
	if err := checkColumns(pf, schema, unknownVersion); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("block %s: %w", dir, err)
	}
	return &fingerprintBlock{dir: dir, meta: meta, file: f, pf: pf, schema: schema, readerOptions: readerOptions}, nil
}

func (b *fingerprintBlock) close() error { return b.file.Close() }

func fingerprintVersion(meta *backend.BlockMeta) string {
	return meta.Options[vparquet5.TraceSignatureVersionOption]
}

// scan calls fn with every row of the signed block b and its row number, in
// order. fn must copy anything it keeps: the row is reused.
func (b *fingerprintBlock) scan(fn func(row int64, r *fingerprintRow) error) error {
	reader := parquet.NewGenericReader[*fingerprintRow](b.pf)
	defer reader.Close()
	rows := make([]*fingerprintRow, fingerprintScanBatch)
	for i := range rows {
		rows[i] = &fingerprintRow{}
	}
	var next int64
	for {
		n, err := reader.Read(rows)
		for _, r := range rows[:n] {
			if err := fn(next, r); err != nil {
				return err
			}
			next++
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("reading %s: %w", b.file.Name(), err)
		}
	}
	if next != b.pf.NumRows() {
		return fmt.Errorf("read %d of %d rows of %s", next, b.pf.NumRows(), b.file.Name())
	}
	return nil
}

// findTrace returns the row number of traceID in b, or false if b does not
// hold it. Trace IDs are unique within a block.
func (b *fingerprintBlock) findTrace(ctx context.Context, traceID []byte) (int64, bool, error) {
	col, _, maxDef := pq.GetColumnIndexByPath(b.pf, vparquet5.TraceIDColumnName)
	if col == -1 {
		return 0, false, fmt.Errorf("block %s has no %s column", b.dir, vparquet5.TraceIDColumnName)
	}
	iter := pq.NewSyncIterator(ctx, b.pf.RowGroups(), col,
		pq.SyncIteratorOptPredicate(pq.NewStringInPredicate([]string{string(traceID)})),
		pq.SyncIteratorOptMaxDefinitionLevel(maxDef),
	)
	defer iter.Close()
	res, err := iter.Next()
	if err != nil {
		return 0, false, fmt.Errorf("searching %s: %w", b.file.Name(), err)
	}
	if res == nil {
		return 0, false, nil
	}
	return int64(res.RowNumber[0]), true, nil
}

// readTraces calls fn with the trace in each of the given rows of the signed
// block b, which must be in ascending order, and the row's index in rows. It
// decodes one trace at a time.
func (b *fingerprintBlock) readTraces(rows []int64, fn func(i int, tr *tempopb.Trace) error) error {
	// Seeking to a row uses the page indexes, and reading a row seeks in
	// every column, so read the columns' pages in parallel.
	pf, err := parquet.OpenFile(b.file, b.pf.Size(), parquet.FileSchema(b.schema), parquet.FileReadMode(parquet.ReadModeAsync))
	if err != nil {
		return fmt.Errorf("opening %s: %w", b.file.Name(), err)
	}
	reader := parquet.NewGenericReader[*vparquet5.Trace](pf, b.readerOptions...)
	defer reader.Close()
	for i, row := range rows {
		if err := reader.SeekToRow(row); err != nil {
			return fmt.Errorf("seeking to row %d of %s: %w", row, b.file.Name(), err)
		}
		buf := []*vparquet5.Trace{{}}
		n, err := reader.Read(buf)
		if n != 1 {
			if err == nil || errors.Is(err, io.EOF) {
				err = fmt.Errorf("row %d does not exist", row)
			}
			return fmt.Errorf("reading row %d of %s: %w", row, b.file.Name(), err)
		}
		if err := fn(i, vparquet5.ParquetTraceToTempopbTrace(b.meta, buf[0])); err != nil {
			return err
		}
	}
	return nil
}

// storedResult returns the fingerprint stored in a row of a signed block, or
// false if the row has none.
func storedResult(s vparquet5.TraceSimilarity) (tracefingerprint.Result, bool) {
	// A computed fingerprint always has at least one shingle, so a count of 0
	// is how the writer stores "no fingerprint".
	if s.ShingleCount == 0 {
		return tracefingerprint.Result{}, false
	}
	return tracefingerprint.Result{
		Version:      tracefingerprint.Version,
		Status:       tracefingerprint.StatusComputed,
		ShingleCount: s.ShingleCount,
		Fingerprint:  s.Signature,
	}, true
}

// checkOutputPath fails if creating path, and the directories leading to it,
// could create a file that changes how Tempo treats a block, such as
// meta.deleted.json, whose presence alone gets a local block deleted.
func checkOutputPath(flag, path string) error {
	for _, name := range strings.Split(filepath.ToSlash(filepath.Clean(path)), "/") {
		if isReservedFileName(name) {
			return fmt.Errorf("%s cannot create %s, a block file that Tempo acts on", flag, name)
		}
	}
	return nil
}

// writeNewFile creates the file path, which must not exist, and calls write
// with a buffered writer to it. On Unix only the current user can read the
// file, since it can hold trace data. If writing or closing the file fails,
// it removes the file.
func writeNewFile(path string, write func(io.Writer) error) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	err = write(w)
	if err == nil {
		err = w.Flush()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		err = errors.Join(err, removeFile(path))
	}
	return err
}

// removeFile removes path. A file that is already gone is not an error.
func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// writeJSONOutput writes the result of fn as JSON to stdout, or to the new
// file path. It creates the file before calling fn and never replaces one,
// because path could name a block file or a trace file that fn writes.
func writeJSONOutput(path string, pretty bool, fn func() (any, error)) error {
	encode := func(w io.Writer) error {
		v, err := fn()
		if err != nil {
			return err
		}
		enc := json.NewEncoder(w)
		if pretty {
			enc.SetIndent("", "  ")
		}
		return enc.Encode(v)
	}
	if path == "" {
		return encode(os.Stdout)
	}
	return writeNewFile(path, encode)
}

type fingerprintsInspectCmd struct {
	Blocks []string `arg:"" help:"vParquet5 block directories, or their data.parquet files, to inspect."`
	Traces int      `help:"Also list the first N rows of each block with fingerprints: trace ID, shingle count and fingerprint." default:"0"`
	Out    string   `short:"o" type:"path" help:"New file to write output to, instead of stdout" default:""`
	Pretty bool     `help:"Pretty-print JSON output"`
}

type inspectBlock struct {
	Path     string `json:"path"`
	BlockID  string `json:"blockID"`
	TenantID string `json:"tenantID"`
	Version  string `json:"version"`
	// FingerprintVersion is the block's fingerprint version, or empty if it
	// stores none. The counts below are omitted for versions this command
	// doesn't know.
	FingerprintVersion    string         `json:"fingerprintVersion"`
	Rows                  int64          `json:"rows"`
	WithFingerprint       *int64         `json:"withFingerprint,omitempty"`
	WithoutFingerprint    *int64         `json:"withoutFingerprint,omitempty"`
	Shingles              *distribution  `json:"shingles,omitempty"`
	SimilarityColumnBytes int64          `json:"similarityColumnBytes"`
	SimilarityColumnShare float64        `json:"similarityColumnShareOfDataFile"`
	Traces                []inspectTrace `json:"traces,omitempty"`
}

type inspectTrace struct {
	TraceID      string `json:"traceID"`
	ShingleCount uint32 `json:"shingleCount"`
	// Fingerprint is hex-encoded, or empty if the trace has none.
	Fingerprint string `json:"fingerprint,omitempty"`
}

func (cmd *fingerprintsInspectCmd) Run(_ *globalOptions) error {
	if cmd.Traces < 0 {
		return fmt.Errorf("--traces must not be negative, got %d", cmd.Traces)
	}
	if err := checkOutputPath("--out", cmd.Out); err != nil {
		return err
	}
	return writeJSONOutput(cmd.Out, cmd.Pretty, func() (any, error) {
		out := make([]inspectBlock, 0, len(cmd.Blocks))
		for _, path := range cmd.Blocks {
			res, err := cmd.inspect(path)
			if err != nil {
				return nil, err
			}
			out = append(out, res)
		}
		return out, nil
	})
}

func (cmd *fingerprintsInspectCmd) inspect(path string) (inspectBlock, error) {
	dir, meta, err := readFingerprintBlockMeta(path)
	if err != nil {
		return inspectBlock{}, err
	}
	b, err := openFingerprintBlock(dir, meta)
	if err != nil {
		return inspectBlock{}, err
	}
	defer b.close()
	res := inspectBlock{
		Path:               dir,
		BlockID:            meta.BlockID.String(),
		TenantID:           meta.TenantID,
		Version:            meta.Version,
		FingerprintVersion: fingerprintVersion(meta),
		Rows:               b.pf.NumRows(),
	}
	res.SimilarityColumnBytes, _ = similarityColumnBytes(b.pf)
	res.SimilarityColumnShare = float64(res.SimilarityColumnBytes) / float64(b.pf.Size())

	var with, without int64
	switch res.FingerprintVersion {
	case vparquet5.TraceSignatureVersionV1:
		shingles := newDistributionBuilder(1)
		err = b.scan(func(_ int64, r *fingerprintRow) error {
			fp, ok := storedResult(r.Similarity)
			if ok {
				with++
				shingles.add(uint64(fp.ShingleCount))
			} else {
				without++
			}
			if len(res.Traces) < cmd.Traces {
				t := inspectTrace{TraceID: hex.EncodeToString(r.TraceID), ShingleCount: r.Similarity.ShingleCount}
				if ok {
					t.Fingerprint = hex.EncodeToString(fp.Fingerprint[:])
				}
				res.Traces = append(res.Traces, t)
			}
			return nil
		})
		if err != nil {
			return inspectBlock{}, err
		}
		d := shingles.distribution()
		res.Shingles = &d
	case vparquet5.TraceSignatureVersionNone:
		without = res.Rows
	default:
		return res, nil
	}
	res.WithFingerprint, res.WithoutFingerprint = &with, &without
	return res, nil
}

type fingerprintsSimilarCmd struct {
	Blocks        []string `arg:"" help:"vParquet5 block directories, or their data.parquet files, written with fingerprints (parquet rewrite --fingerprint v1)."`
	TraceID       string   `name:"trace-id" xor:"query" required:"" help:"Find traces similar to this trace ID, read from the given blocks and combined across them."`
	Trace         string   `type:"path" xor:"query" required:"" help:"Find traces similar to the trace in this JSON file, in the formats traces-diff reads."`
	Limit         int      `help:"Maximum number of candidates to return, 1 to 10000." default:"10"`
	MinSimilarity float64  `name:"min-similarity" help:"Lowest estimated similarity to return, 0 to 1. Traces estimated at 0 are never returned." default:"0"`
	Exact         bool     `help:"Also compute each candidate's exact Jaccard similarity from its shingles."`
	WriteTraces   string   `name:"write-traces" type:"path" help:"Write the query trace and each candidate trace as JSON files in this directory, for traces-diff." default:""`
	Out           string   `short:"o" type:"path" help:"New file to write output to, instead of stdout" default:""`
	Pretty        bool     `help:"Pretty-print JSON output"`
}

type similarResult struct {
	FingerprintVersion string             `json:"fingerprintVersion"`
	Query              similarQuery       `json:"query"`
	Scanned            similarScanned     `json:"scanned"`
	Candidates         []similarCandidate `json:"candidates"`
	// TiesAtCutoff counts the traces left out that have the same estimated
	// similarity as the last candidate, so the cutoff between them is
	// arbitrary.
	TiesAtCutoff int                 `json:"tiesAtCutoff"`
	Warnings     []tracediff.Warning `json:"warnings,omitempty"`
}

type similarQuery struct {
	// Source is "trace-id" or "file".
	Source string `json:"source"`
	// TraceID is the query's trace ID, empty if the spans of a query file
	// have none.
	TraceID string `json:"traceID,omitempty"`
	File    string `json:"file,omitempty"`
	// Blocks lists the blocks that hold the query trace, for a trace ID query.
	Blocks       []string `json:"blocks,omitempty"`
	ShingleCount uint32   `json:"shingleCount"`
	TraceFile    string   `json:"traceFile,omitempty"`
}

type similarScanned struct {
	Blocks             int   `json:"blocks"`
	Rows               int64 `json:"rows"`
	WithFingerprint    int64 `json:"withFingerprint"`
	WithoutFingerprint int64 `json:"withoutFingerprint"`
}

type similarCandidate struct {
	BlockID      string   `json:"blockID"`
	TraceID      string   `json:"traceID"`
	Similarity   float64  `json:"similarity"`
	ShingleCount uint32   `json:"shingleCount"`
	ExactJaccard *float64 `json:"exactJaccard,omitempty"`
	TraceFile    string   `json:"traceFile,omitempty"`

	block   int
	row     int64
	traceID []byte
}

// similarBlock is a block to search. It is opened only while a step of the
// search reads it, so a search holds one block open at a time.
type similarBlock struct {
	dir  string
	meta *backend.BlockMeta
}

// withOpen opens b, calls fn with it and closes it.
func (b similarBlock) withOpen(fn func(*fingerprintBlock) error) error {
	fb, err := openFingerprintBlock(b.dir, b.meta)
	if err != nil {
		return err
	}
	defer fb.close()
	return fn(fb)
}

// similarBlocks reads the metas of the blocks at paths and checks that each
// has v1 fingerprints and is given once. It returns the blocks in block ID
// order, the order a trace ID query combines its fragments in, so the query
// does not depend on the order of the arguments.
func similarBlocks(paths []string) ([]similarBlock, error) {
	blocks := make([]similarBlock, 0, len(paths))
	seen := make(map[backend.UUID]string, len(paths))
	for _, path := range paths {
		dir, meta, err := readFingerprintBlockMeta(path)
		if err != nil {
			return nil, err
		}
		if fingerprintVersion(meta) != vparquet5.TraceSignatureVersionV1 {
			return nil, fmt.Errorf("block %s has no %s fingerprints: rewrite it with tempo-cli parquet rewrite --fingerprint %s",
				dir, vparquet5.TraceSignatureVersionV1, vparquet5.TraceSignatureVersionV1)
		}
		if other, ok := seen[meta.BlockID]; ok {
			return nil, fmt.Errorf("block %s is given twice: %s and %s", meta.BlockID, other, dir)
		}
		seen[meta.BlockID] = dir
		blocks = append(blocks, similarBlock{dir: dir, meta: meta})
	}
	slices.SortFunc(blocks, func(a, b similarBlock) int {
		return strings.Compare(a.meta.BlockID.String(), b.meta.BlockID.String())
	})
	return blocks, nil
}

// Run writes the result, and removes the trace files the run wrote if it
// fails.
func (cmd *fingerprintsSimilarCmd) Run(_ *globalOptions) error {
	if err := checkOutputPath("--out", cmd.Out); err != nil {
		return err
	}
	if err := checkOutputPath("--write-traces", cmd.WriteTraces); err != nil {
		return err
	}
	// The output file can be in the trace directory, which must exist before
	// writeJSONOutput creates the file.
	if cmd.WriteTraces != "" {
		if err := os.MkdirAll(cmd.WriteTraces, 0o700); err != nil {
			return err
		}
	}
	var res *similarResult
	err := writeJSONOutput(cmd.Out, cmd.Pretty, func() (any, error) {
		var err error
		res, err = cmd.run(context.Background())
		return res, err
	})
	if err != nil && res != nil {
		err = errors.Join(err, removeTraceFiles(res))
	}
	return err
}

func (cmd *fingerprintsSimilarCmd) run(ctx context.Context) (*similarResult, error) {
	if cmd.Limit < 1 || cmd.Limit > maxSimilarLimit {
		return nil, fmt.Errorf("--limit must be between 1 and %d, got %d", maxSimilarLimit, cmd.Limit)
	}
	if cmd.MinSimilarity < 0 || cmd.MinSimilarity > 1 || math.IsNaN(cmd.MinSimilarity) {
		return nil, fmt.Errorf("--min-similarity must be between 0 and 1, got %v", cmd.MinSimilarity)
	}
	if (cmd.TraceID == "") == (cmd.Trace == "") {
		return nil, errors.New("pass exactly one of --trace-id and --trace")
	}
	blocks, err := similarBlocks(cmd.Blocks)
	if err != nil {
		return nil, err
	}

	res := &similarResult{FingerprintVersion: tracefingerprint.Version}
	query, exclude, err := cmd.query(ctx, blocks, res)
	if err != nil {
		return nil, err
	}

	var f tracefingerprint.Fingerprinter
	queryResult := f.Fingerprint(query.Trace)
	switch queryResult.Status {
	case tracefingerprint.StatusComputed:
	case tracefingerprint.StatusEmpty:
		return nil, errors.New("the query trace has no spans, so it has no fingerprint")
	default:
		return nil, errors.New("the query trace has no fingerprint: its spans' parents form a cycle")
	}
	res.Query.ShingleCount = queryResult.ShingleCount

	top, err := scanSimilar(blocks, &queryResult, exclude, cmd.MinSimilarity, cmd.Limit, res)
	if err != nil {
		return nil, err
	}
	res.Candidates = top

	if cmd.Exact || cmd.WriteTraces != "" {
		// res lists the trace files written before the error, for Run to
		// remove.
		if err := cmd.readCandidates(blocks, query, res); err != nil {
			return res, err
		}
	}
	return res, nil
}

// query returns the query trace and the trace ID to leave out of the
// candidates: the query's own, or nil if a query file's spans have none. The
// response keeps a query file's status, which says if the trace is partial.
func (cmd *fingerprintsSimilarCmd) query(ctx context.Context, blocks []similarBlock, res *similarResult) (*tempopb.TraceByIDResponse, []byte, error) {
	if cmd.Trace != "" {
		resp, warnings, err := readTraceJSONFile(cmd.Trace, "query")
		if err != nil {
			return nil, nil, fmt.Errorf("reading --trace %s: %w", cmd.Trace, err)
		}
		id, err := queryTraceID(resp.Trace)
		if err != nil {
			return nil, nil, fmt.Errorf("--trace %s: %w", cmd.Trace, err)
		}
		res.Warnings = warnings
		res.Query = similarQuery{Source: "file", File: cmd.Trace}
		if id != nil {
			res.Query.TraceID = hex.EncodeToString(id)
		}
		return resp, id, nil
	}

	id, err := util.HexStringToTraceID(cmd.TraceID)
	if err != nil {
		return nil, nil, fmt.Errorf("--trace-id: %w", err)
	}
	res.Query = similarQuery{Source: "trace-id", TraceID: hex.EncodeToString(id)}
	combiner := trace.NewCombiner(0, true)
	var tenant string
	for _, b := range blocks {
		err := b.withOpen(func(fb *fingerprintBlock) error {
			row, ok, err := fb.findTrace(ctx, id)
			if err != nil || !ok {
				return err
			}
			if len(res.Query.Blocks) > 0 && b.meta.TenantID != tenant {
				return fmt.Errorf("trace %s is in blocks of tenants %s and %s: search the blocks of one tenant", res.Query.TraceID, tenant, b.meta.TenantID)
			}
			tenant = b.meta.TenantID
			err = fb.readTraces([]int64{row}, func(_ int, tr *tempopb.Trace) error {
				_, err := combiner.Consume(tr)
				return err
			})
			if err != nil {
				return fmt.Errorf("reading trace %s from block %s: %w", res.Query.TraceID, b.dir, err)
			}
			res.Query.Blocks = append(res.Query.Blocks, b.meta.BlockID.String())
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	if len(res.Query.Blocks) == 0 {
		return nil, nil, fmt.Errorf("trace %s is in none of the blocks", res.Query.TraceID)
	}
	tr, _ := combiner.Result()
	return &tempopb.TraceByIDResponse{Trace: tr}, id, nil
}

// queryTraceID returns the trace ID of the spans in tr, in the 16-byte form
// blocks store, or nil if they have none. It fails if tr has spans of more
// than one trace.
func queryTraceID(tr *tempopb.Trace) ([]byte, error) {
	var id []byte
	for _, rs := range tr.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			for _, s := range ss.Spans {
				if len(s.TraceId) == 0 {
					continue
				}
				if len(s.TraceId) > 16 {
					return nil, fmt.Errorf("trace ID %x is longer than 16 bytes", s.TraceId)
				}
				spanTraceID := util.PadTraceIDTo16Bytes(s.TraceId)
				if id == nil {
					id = spanTraceID
				} else if !bytes.Equal(id, spanTraceID) {
					return nil, fmt.Errorf("the file holds spans of traces %x and %x: pass one trace", id, spanTraceID)
				}
			}
		}
	}
	return id, nil
}

// scanSimilar returns the up to limit rows of blocks most similar to query,
// best first, and fills in res.Scanned and res.TiesAtCutoff. It leaves out
// the rows of trace exclude, unless exclude is nil.
func scanSimilar(blocks []similarBlock, query *tracefingerprint.Result, exclude []byte, minSimilarity float64, limit int, res *similarResult) ([]similarCandidate, error) {
	top := &candidateHeap{}
	// counts counts the qualifying rows at each score, for TiesAtCutoff.
	counts := map[float64]int{}
	res.Scanned.Blocks = len(blocks)
	for i, b := range blocks {
		blockID := b.meta.BlockID.String()
		err := b.withOpen(func(fb *fingerprintBlock) error {
			return fb.scan(func(row int64, r *fingerprintRow) error {
				res.Scanned.Rows++
				fp, ok := storedResult(r.Similarity)
				if !ok {
					res.Scanned.WithoutFingerprint++
					return nil
				}
				res.Scanned.WithFingerprint++
				if exclude != nil && bytes.Equal(r.TraceID, exclude) {
					return nil
				}
				score, err := tracefingerprint.Similarity(query, &fp)
				if err != nil {
					return fmt.Errorf("comparing with trace %x in block %s: %w", r.TraceID, blockID, err)
				}
				if score == 0 || score < minSimilarity {
					return nil
				}
				counts[score]++
				c := similarCandidate{BlockID: blockID, Similarity: score, ShingleCount: fp.ShingleCount, block: i, row: row, traceID: r.TraceID}
				if top.Len() < limit {
					c.traceID = bytes.Clone(r.TraceID)
					heap.Push(top, c)
				} else if c.better(top.candidates[0]) {
					c.traceID = bytes.Clone(r.TraceID)
					top.candidates[0] = c
					heap.Fix(top, 0)
				}
				return nil
			})
		})
		if err != nil {
			return nil, err
		}
	}

	out := top.candidates
	slices.SortFunc(out, func(a, b similarCandidate) int {
		switch {
		case a.better(b):
			return -1
		case b.better(a):
			return 1
		}
		return 0
	})
	for i := range out {
		out[i].TraceID = hex.EncodeToString(out[i].traceID)
	}
	if len(out) == limit {
		last := out[len(out)-1].Similarity
		kept := 0
		for _, c := range out {
			if c.Similarity == last {
				kept++
			}
		}
		res.TiesAtCutoff = counts[last] - kept
	}
	if out == nil {
		out = []similarCandidate{}
	}
	return out, nil
}

// better orders candidates by score, highest first, then by block ID and
// trace ID so results do not depend on the order of the blocks or rows.
func (c similarCandidate) better(o similarCandidate) bool {
	if c.Similarity != o.Similarity {
		return c.Similarity > o.Similarity
	}
	if c.BlockID != o.BlockID {
		return c.BlockID < o.BlockID
	}
	return bytes.Compare(c.traceID, o.traceID) < 0
}

// candidateHeap is a min-heap with the worst candidate at the root.
type candidateHeap struct{ candidates []similarCandidate }

func (h *candidateHeap) Len() int { return len(h.candidates) }

func (h *candidateHeap) Less(i, j int) bool { return h.candidates[j].better(h.candidates[i]) }

func (h *candidateHeap) Swap(i, j int) {
	h.candidates[i], h.candidates[j] = h.candidates[j], h.candidates[i]
}

func (h *candidateHeap) Push(x any) {
	c, ok := x.(similarCandidate)
	if !ok {
		panic(fmt.Sprintf("candidateHeap.Push: %T is not a similarCandidate", x))
	}
	h.candidates = append(h.candidates, c)
}

func (h *candidateHeap) Pop() any {
	last := h.candidates[len(h.candidates)-1]
	h.candidates = h.candidates[:len(h.candidates)-1]
	return last
}

// readCandidates reads the candidate traces and adds the exact Jaccard
// similarity and trace files the command asks for, in the existing directory
// cmd.WriteTraces. res lists each trace file once it is written, so a caller
// can remove them if readCandidates fails.
func (cmd *fingerprintsSimilarCmd) readCandidates(blocks []similarBlock, query *tempopb.TraceByIDResponse, res *similarResult) error {
	if cmd.WriteTraces != "" {
		path := filepath.Join(cmd.WriteTraces, "query.json")
		var msg proto.Message = query.Trace
		if query.Status == tempopb.PartialStatus_PARTIAL {
			// traces-diff warns about a partial query too.
			msg = query
		}
		if err := writeTraceJSON(path, msg); err != nil {
			return err
		}
		res.Query.TraceFile = path
	}

	var f tracefingerprint.Fingerprinter
	var queryShingles, shingles []uint64
	if cmd.Exact {
		// The query has a computed fingerprint, so it has no parent cycle.
		queryShingles, _ = f.ShingleHashes(nil, query.Trace)
	}
	byBlock := map[int][]int{}
	for i, c := range res.Candidates {
		byBlock[c.block] = append(byBlock[c.block], i)
	}
	for block, idx := range byBlock {
		slices.SortFunc(idx, func(a, b int) int {
			return cmp.Compare(res.Candidates[a].row, res.Candidates[b].row)
		})
		rows := make([]int64, len(idx))
		for i, ci := range idx {
			rows[i] = res.Candidates[ci].row
		}
		err := blocks[block].withOpen(func(fb *fingerprintBlock) error {
			return fb.readTraces(rows, func(i int, tr *tempopb.Trace) error {
				c := &res.Candidates[idx[i]]
				if cmd.Exact {
					var ok bool
					shingles, ok = f.ShingleHashes(shingles[:0], tr)
					if !ok {
						return fmt.Errorf("trace %s in block %s has a stored fingerprint, but its spans' parents form a cycle, so it has no exact similarity",
							c.TraceID, c.BlockID)
					}
					exact := jaccard(queryShingles, shingles)
					c.ExactJaccard = &exact
				}
				if cmd.WriteTraces != "" {
					path := filepath.Join(cmd.WriteTraces, c.BlockID+"-"+c.TraceID+".json")
					if err := writeTraceJSON(path, tr); err != nil {
						return err
					}
					c.TraceFile = path
				}
				return nil
			})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// removeTraceFiles removes the trace files that res lists, which are only
// files the command created, and returns the errors of those it could not
// remove.
func removeTraceFiles(res *similarResult) error {
	var errs []error
	if res.Query.TraceFile != "" {
		errs = append(errs, removeFile(res.Query.TraceFile))
	}
	for _, c := range res.Candidates {
		if c.TraceFile != "" {
			errs = append(errs, removeFile(c.TraceFile))
		}
	}
	return errors.Join(errs...)
}

// writeTraceJSON writes msg, a trace or a TraceByIDResponse, to the new file
// path in the JSON format tempo-cli query trace-id prints and traces-diff
// reads.
func writeTraceJSON(path string, msg proto.Message) error {
	return writeNewFile(path, func(w io.Writer) error {
		return (&jsonpb.Marshaler{}).Marshal(w, msg)
	})
}
