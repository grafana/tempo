package otlpgrpc

import (
	"errors"
	"strings"

	"github.com/grafana/dskit/flagext"
)

type Config struct {
	Endpoints flagext.StringSlice `yaml:"endpoints"`
	TLS       TLSConfig           `yaml:"tls"`
}

func (cfg *Config) Validate() error {
	hasEndpoint := false
	for _, endpoint := range cfg.Endpoints {
		if strings.TrimSpace(endpoint) != "" {
			hasEndpoint = true
			break
		}
	}
	if !hasEndpoint {
		return errors.New("at least one endpoint must be specified")
	}

	return cfg.TLS.Validate()
}

type TLSConfig struct {
	Insecure bool   `yaml:"insecure"`
	CertFile string `yaml:"cert_file"`
}

func (cfg *TLSConfig) Validate() error {
	if cfg.Insecure {
		return nil
	}

	if cfg.CertFile == "" {
		return errors.New("cert_file is empty")
	}

	return nil
}
