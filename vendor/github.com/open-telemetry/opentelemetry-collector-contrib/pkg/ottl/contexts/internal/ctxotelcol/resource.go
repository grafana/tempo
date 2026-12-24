// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ctxotelcol // import "github.com/open-telemetry/opentelemetry-collector-contrib/pkg/ottl/contexts/internal/ctxotelcol"

import (
	"context"
	"errors"
	"fmt"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/pdata/pcommon"

	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/ottl"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/ottl/contexts/internal/ctxerror"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/ottl/contexts/internal/ctxutil"
)

var errResourceUninitialized = errors.New(
	"the \"otelcol.telemetry.resource\" paths cannot be used: the component's telemetry settings do not contain an initialized resource",
)

func accessTelemetry[K any](path ottl.Path[K], set component.TelemetrySettings) (ottl.GetSetter[K], error) {
	nextPath := path.Next()
	if nextPath == nil {
		return nil, ctxerror.New(path.Name(), path.String(), Name, DocRef)
	}
	switch nextPath.Name() {
	case "resource":
		return accessResource[K](nextPath, set)
	default:
		return nil, ctxerror.New(nextPath.Name(), nextPath.String(), Name, DocRef)
	}
}

func accessResource[K any](path ottl.Path[K], set component.TelemetrySettings) (ottl.GetSetter[K], error) {
	nextPath := path.Next()
	if nextPath == nil {
		return nil, ctxerror.New(path.Name(), path.String(), Name, DocRef)
	}
	// A zero-value pcommon.Resource has no backing data and panics when accessed.
	if set.Resource == (pcommon.Resource{}) {
		return nil, errResourceUninitialized
	}
	switch nextPath.Name() {
	case "attributes":
		if nextPath.Keys() == nil {
			return accessResourceAttributes[K](set.Resource), nil
		}
		return accessResourceAttributesKey(set.Resource, nextPath.Keys()), nil
	case "schema_url":
		return ottl.StandardGetSetter[K]{
			Getter: func(context.Context, K) (any, error) {
				return set.ResourceSchemaURL, nil
			},
			Setter: func(context.Context, K, any) error {
				return fmt.Errorf(readOnlyPathErrMsg, "otelcol.telemetry.resource.schema_url")
			},
		}, nil
	default:
		return nil, ctxerror.New(nextPath.Name(), nextPath.String(), Name, DocRef)
	}
}

func accessResourceAttributes[K any](res pcommon.Resource) ottl.StandardGetSetter[K] {
	return ottl.StandardGetSetter[K]{
		Getter: func(context.Context, K) (any, error) {
			m := pcommon.NewMap()
			res.Attributes().CopyTo(m)
			return m, nil
		},
		Setter: func(context.Context, K, any) error {
			return fmt.Errorf(readOnlyPathErrMsg, "otelcol.telemetry.resource.attributes")
		},
	}
}

func accessResourceAttributesKey[K any](res pcommon.Resource, keys []ottl.Key[K]) ottl.StandardGetSetter[K] {
	return ottl.StandardGetSetter[K]{
		Getter: func(ctx context.Context, tCtx K) (any, error) {
			val, err := ctxutil.GetMapValue(ctx, tCtx, res.Attributes(), keys)
			if err != nil {
				return nil, err
			}
			// Copy non-scalar values so callers can never mutate the resource.
			switch v := val.(type) {
			case pcommon.Map:
				m := pcommon.NewMap()
				v.CopyTo(m)
				return m, nil
			case pcommon.Slice:
				s := pcommon.NewSlice()
				v.CopyTo(s)
				return s, nil
			}
			return val, nil
		},
		Setter: func(context.Context, K, any) error {
			return fmt.Errorf(readOnlyPathErrMsg, "otelcol.telemetry.resource.attributes")
		},
	}
}
