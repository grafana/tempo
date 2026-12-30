package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/grafana/dskit/flagext"

	"github.com/alecthomas/kong"
	"go.yaml.in/yaml/v2"

	"github.com/grafana/tempo/v3/cmd/tempo/app"
	"github.com/grafana/tempo/v3/tempodb"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/backend/azure"
	"github.com/grafana/tempo/v3/tempodb/backend/gcs"
	"github.com/grafana/tempo/v3/tempodb/backend/local"
	"github.com/grafana/tempo/v3/tempodb/backend/s3"
	"github.com/grafana/tempo/v3/tempodb/backend/s3express"
)

type globalOptions struct {
	ConfigFile string `type:"path" short:"c" help:"Path to tempo config file"`
}

type outputOptions struct {
	Out    string `short:"o" help:"File to write output to, instead of stdout" default:""`
	Format string `short:"f" help:"Output format (jsonnet/yaml)" enum:"jsonnet,yaml" default:"yaml"`
}

type backendOptions struct {
	Backend string `help:"backend to connect to (s3/s3express/gcs/local/azure), optional, overrides backend in config file" enum:",s3,s3express,gcs,local,azure" default:""`
	Bucket  string `help:"bucket (or path on local backend) to scan, optional, overrides bucket in config file"`

	S3Endpoint         string `name:"s3-endpoint" help:"s3 or s3express endpoint (s3.dualstack.us-east-2.amazonaws.com), optional, overrides endpoint in config file"`
	S3User             string `name:"s3-user" help:"s3 or s3express username, optional, overrides username in config file"`
	S3Pass             string `name:"s3-pass" help:"s3 or s3express password, optional, overrides password in config file"`
	InsecureSkipVerify bool   `name:"insecure-skip-verify" help:"skip TLS verification, only applies to S3, S3 Express and GCS" default:"false"`
}

// apply overrides the trace storage config with the options that are set.
func (b *backendOptions) apply(trace *tempodb.Config) {
	if b.Backend != "" {
		trace.Backend = b.Backend
	}

	if b.Bucket != "" {
		trace.Local.Path = b.Bucket
		trace.GCS.BucketName = b.Bucket
		trace.Azure.ContainerName = b.Bucket
	}
	trace.GCS.Insecure = b.InsecureSkipVerify

	// s3express takes the options of s3
	for _, cfg := range []*s3.Config{trace.S3, &trace.S3Express.Config} {
		if b.Bucket != "" {
			cfg.Bucket = b.Bucket
		}

		cfg.InsecureSkipVerify = b.InsecureSkipVerify

		if b.S3User != "" {
			cfg.AccessKey = b.S3User
		}

		if b.S3Pass != "" {
			cfg.SecretKey = flagext.SecretWithValue(b.S3Pass)
		}

		if b.S3Endpoint != "" {
			cfg.Endpoint = b.S3Endpoint
		}
	}
}

var cli struct {
	globalOptions

	List struct {
		Blocks            listBlocksCmd            `cmd:"" help:"List information about all blocks in a bucket"`
		CompactionSummary listCompactionSummaryCmd `cmd:"" help:"List summary of data by compaction level"`
		CacheSummary      listCacheSummaryCmd      `cmd:"" help:"List summary of bloom sizes per day per compaction level"`
		Column            listColumnCmd            `cmd:"" help:"List values in a given column"`
	} `cmd:""`

	Analyse struct {
		Block  analyseBlockCmd  `cmd:"" help:"Analyse block in a bucket"`
		Blocks analyseBlocksCmd `cmd:"" help:"Analyse blocks in a bucket"`
	} `cmd:""`

	View struct {
		Schema  viewSchemaCmd `cmd:"" help:"View parquet schema"`
		Heatmap heatmapCmd    `cmd:"" help:"Interactive TUI showing where a TraceQL query matches within a vParquet5 block"`
	} `cmd:""`

	Benchmark struct {
		Profile benchmarkProfileCmd `cmd:"" help:"Profile a block for read-path benchmarking"`
		Run     benchmarkRunCmd     `cmd:"" help:"Run read-path benchmark queries against a block"`
		Compare benchmarkCompareCmd `cmd:"" help:"Compare two or more benchmark runs"`
	} `cmd:""`

	Gen struct {
		AttrIndex attrIndexCmd `cmd:"" help:"Generate an attribute index for a parquet block (EXPERIMENTAL)"`
	} `cmd:""`

	Query struct {
		API struct {
			TraceID         queryTraceIDCmd         `cmd:"" help:"query Tempo by trace ID"`
			SearchTags      querySearchTagsCmd      `cmd:"" help:"query Tempo search tags"`
			SearchTagValues querySearchTagValuesCmd `cmd:"" help:"query Tempo search tag values"`
			Search          querySearchCmd          `cmd:"" help:"query Tempo search"`
			Metrics         metricsQueryCmd         `cmd:"" help:"query Tempo metrics query range"`
		} `cmd:""`
		TraceID      queryBlocksCmd       `cmd:"" help:"query for a traceid directly from backend blocks"`
		TraceSummary queryTraceSummaryCmd `cmd:"" help:"query summary for a traceid directly from backend blocks"`
		Search       searchBlocksCmd      `cmd:"" help:"search for a traceid directly from backend blocks"`
	} `cmd:""`

	RewriteBlocks struct {
		DropTraces dropTracesCmd `cmd:"" help:"rewrite blocks with given trace ids redacted"`
	} `cmd:""`

	Parquet struct {
		Convert4to5 convertParquet4to5 `cmd:"" help:"convert an existing vParquet4 file to vParquet5 block"`
		Rewrite     parquetRewrite     `cmd:"" help:"rewrite an existing parquet block using its detected encoding"`
	} `cmd:""`

	Migrate struct {
		Tenant             migrateTenantCmd             `cmd:"" help:"migrate tenant between two backends"`
		OverridesConfig    migrateOverridesConfigCmd    `cmd:"" help:"migrate legacy overrides to the new scoped format. Reads a full tempo config and outputs only the migrated overrides section."`
		OverridesPerTenant migrateOverridesPerTenantCmd `cmd:"" help:"migrate a legacy per-tenant overrides file to the new scoped format."`
		Config             migrateConfigCmd             `cmd:"" help:"migrate a Tempo 2.x config to a valid 3.0 config"`
	} `cmd:""`

	Suggest struct {
		Columns suggestColumnsCmd `cmd:"" help:"Suggest columns for a tenant"`
	} `cmd:""`

	Experimental struct {
		TracesDiff   experimentalTraceDiffCmd `cmd:"" help:"Compare two local trace JSON files and emit an experimental trace-aware diff or summary"`
		Fingerprints struct {
			Inspect fingerprintsInspectCmd `cmd:"" help:"Show the trace fingerprints stored in local vParquet5 blocks"`
			Similar fingerprintsSimilarCmd `cmd:"" help:"Find the traces in local vParquet5 blocks whose fingerprints are most similar to a given trace"`
		} `cmd:""`
	} `cmd:""`

	Redact redactCmd `cmd:"" help:"Submit a redaction request to the backend scheduler"`
}

func main() {
	ctx := kong.Parse(
		&cli,
		kong.UsageOnError(),
		kong.ConfigureHelp(kong.HelpOptions{
			Compact: true,
		}),
	)
	err := ctx.Run(&cli.globalOptions)
	ctx.FatalIfErrorf(err)
}

func loadBackend(b *backendOptions, g *globalOptions) (backend.Reader, backend.Writer, backend.Compactor, error) {
	// Defaults
	cfg := app.Config{}
	cfg.RegisterFlagsAndApplyDefaults("", &flag.FlagSet{})

	// Existing config
	if g.ConfigFile != "" {
		buff, err := os.ReadFile(g.ConfigFile)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to read configFile %s: %w", g.ConfigFile, err)
		}

		err = yaml.UnmarshalStrict(buff, &cfg)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to parse configFile %s: %w", g.ConfigFile, err)
		}
	}

	// cli overrides
	b.apply(&cfg.StorageConfig.Trace)

	var err error
	var r backend.RawReader
	var w backend.RawWriter
	var c backend.Compactor

	switch cfg.StorageConfig.Trace.Backend {
	case backend.Local:
		r, w, c, err = local.New(cfg.StorageConfig.Trace.Local)
	case backend.GCS:
		r, w, c, err = gcs.New(cfg.StorageConfig.Trace.GCS)
	case backend.S3:
		r, w, c, err = s3.New(cfg.StorageConfig.Trace.S3)
	case backend.S3Express:
		r, w, c, err = s3express.New(cfg.StorageConfig.Trace.S3Express)
	case backend.Azure:
		r, w, c, err = azure.New(cfg.StorageConfig.Trace.Azure)
	default:
		err = fmt.Errorf("unknown backend %s", cfg.StorageConfig.Trace.Backend)
	}

	if err != nil {
		return nil, nil, nil, err
	}

	return backend.NewReader(r), backend.NewWriter(w), c, nil
}
