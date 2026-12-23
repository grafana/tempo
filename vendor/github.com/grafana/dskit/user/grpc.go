// Provenance-includes-location: https://github.com/weaveworks/common/blob/main/user/grpc.go
// Provenance-includes-license: Apache-2.0
// Provenance-includes-copyright: Weaveworks Ltd.

package user

import (
	"context"

	"google.golang.org/grpc/metadata"
)

// ExtractFromGRPCRequest extracts the user ID from the request metadata and returns
// the user ID and a context with the user ID injected.
func ExtractFromGRPCRequest(ctx context.Context) (string, context.Context, error) {
	orgIDs := metadata.ValueFromIncomingContext(ctx, lowerOrgIDHeaderName)
	if len(orgIDs) != 1 {
		return "", ctx, ErrNoOrgID
	}

	return orgIDs[0], InjectOrgID(ctx, orgIDs[0]), nil
}

// InjectIntoGRPCRequest injects the orgID from the context into the request metadata.
func InjectIntoGRPCRequest(ctx context.Context) (context.Context, error) {
	orgID, err := ExtractOrgID(ctx)
	if err != nil {
		return ctx, err
	}

	orgIDs := metadata.ValueFromOutgoingContext(ctx, lowerOrgIDHeaderName)
	switch len(orgIDs) {
	case 0:
		return metadata.AppendToOutgoingContext(ctx, lowerOrgIDHeaderName, orgID), nil
	case 1:
		if orgIDs[0] != orgID {
			return ctx, ErrDifferentOrgIDPresent
		}
		return ctx, nil
	default:
		return ctx, ErrTooManyOrgIDs
	}
}
