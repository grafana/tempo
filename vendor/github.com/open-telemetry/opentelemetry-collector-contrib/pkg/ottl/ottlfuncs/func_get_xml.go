// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ottlfuncs // import "github.com/open-telemetry/opentelemetry-collector-contrib/pkg/ottl/ottlfuncs"

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/antchfx/xmlquery"

	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/ottl"
)

// The result of GetXML is limited to (getXMLResultSizeFactor x len(target))
// or minGetXMLResultLimit bytes, whichever is larger.
const (
	minGetXMLResultLimit   = 1 << 20
	getXMLResultSizeFactor = 16
)

type getXMLArguments[K any] struct {
	Target ottl.StringGetter[K]
	XPath  string
}

// NewGetXMLFactory returns a factory for the GetXML OTTL function.
// See https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/main/pkg/ottl/ottlfuncs/README.md#getxml
func NewGetXMLFactory[K any]() ottl.Factory[K] {
	return ottl.NewFactory("GetXML", &getXMLArguments[K]{}, createGetXMLFunction[K])
}

func createGetXMLFunction[K any](_ ottl.FunctionContext, oArgs ottl.Arguments) (ottl.ExprFunc[K], error) {
	args, ok := oArgs.(*getXMLArguments[K])

	if !ok {
		return nil, errors.New("GetXML args must be of type *GetXMLAguments[K]")
	}

	if err := validateXPath(args.XPath); err != nil {
		return nil, err
	}

	return getXML(args.Target, args.XPath), nil
}

// getXML returns a XML formatted string that is a result of matching elements from the target XML.
func getXML[K any](target ottl.StringGetter[K], xPath string) ottl.ExprFunc[K] {
	return func(ctx context.Context, tCtx K) (any, error) {
		var doc *xmlquery.Node
		targetVal, err := target.Get(ctx, tCtx)
		if err != nil {
			return nil, err
		}

		if targetVal == "" {
			return "", nil
		}

		if doc, err = parseNodesXML(targetVal); err != nil {
			return nil, err
		}

		nodes, err := xmlquery.QueryAll(doc, xPath)
		if err != nil {
			return nil, err
		}

		// Write each match on its own and leave the parsed document as it is.
		// Matches can be nested in each other, so they must not be linked
		// together under a new parent.
		maxResultSize := max(minGetXMLResultLimit, getXMLResultSizeFactor*len(targetVal))
		var result strings.Builder
		// A shared buffered writer keeps xmlquery from allocating one per match.
		w := bufio.NewWriter(&result)
		for _, n := range nodes {
			switch n.Type {
			case xmlquery.ElementNode, xmlquery.TextNode:
				err = n.Write(w, true)
			case xmlquery.AttributeNode, xmlquery.CharDataNode:
				// get the value
				value := &xmlquery.Node{
					Type: xmlquery.TextNode,
					Data: n.InnerText(),
				}
				err = value.Write(w, true)
			default:
				continue
			}
			if err != nil {
				return nil, err
			}
			if result.Len()+w.Buffered() > maxResultSize {
				return nil, fmt.Errorf("GetXML result exceeds maximum size of %d bytes", maxResultSize)
			}
		}
		if err := w.Flush(); err != nil {
			return nil, err
		}
		return result.String(), nil
	}
}
