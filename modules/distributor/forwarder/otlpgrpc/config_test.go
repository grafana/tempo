package otlpgrpc

import (
	"testing"

	"github.com/grafana/dskit/flagext"
	"github.com/stretchr/testify/require"
)

func TestConfig_Validate(t *testing.T) {
	type fields struct {
		Endpoints flagext.StringSlice
		TLS       TLSConfig
	}
	tests := []struct {
		name    string
		fields  fields
		wantErr bool
	}{
		{
			name: "ReturnsNoErrorForValidInsecureConfig",
			fields: fields{
				Endpoints: flagext.StringSlice{"localhost:4317"},
				TLS: TLSConfig{
					Insecure: true,
				},
			},
			wantErr: false,
		},
		{
			name: "ReturnsNoErrorForValidSecureConfig",
			fields: fields{
				Endpoints: flagext.StringSlice{"localhost:4317"},
				TLS: TLSConfig{
					Insecure: false,
					CertFile: "/test/path",
				},
			},
			wantErr: false,
		},
		{
			name: "ReturnsErrorForInsecureFalseAndEmptyCertFile",
			fields: fields{
				Endpoints: flagext.StringSlice{"localhost:4317"},
				TLS: TLSConfig{
					Insecure: false,
					CertFile: "",
				},
			},
			wantErr: true,
		},
		{
			name: "ReturnsErrorForNoEndpoints",
			fields: fields{
				Endpoints: nil,
				TLS: TLSConfig{
					Insecure: true,
				},
			},
			wantErr: true,
		},
		{
			name: "ReturnsErrorForEmptyEndpoints",
			fields: fields{
				Endpoints: flagext.StringSlice{},
				TLS: TLSConfig{
					Insecure: true,
				},
			},
			wantErr: true,
		},
		{
			name: "ReturnsErrorForBlankEndpoint",
			fields: fields{
				Endpoints: flagext.StringSlice{"  "},
				TLS: TLSConfig{
					Insecure: true,
				},
			},
			wantErr: true,
		},
		{
			name: "ReturnsNoErrorForResolverURIEndpoint",
			fields: fields{
				Endpoints: flagext.StringSlice{"dns:///tempo:4317"},
				TLS: TLSConfig{
					Insecure: true,
				},
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{
				Endpoints: tt.fields.Endpoints,
				TLS:       tt.fields.TLS,
			}
			err := cfg.Validate()
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
