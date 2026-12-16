package pipeline

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/modules/frontend/querybudget"
)

func TestAdmitQueryBudgetOnce(t *testing.T) {
	decision := querybudget.Decision{Outcome: querybudget.OutcomeDryRunRejected, Query: &querybudget.Query{}}

	tests := []struct {
		name string
		ctx  context.Context

		expectedAdmits int64
		expectedStored querybudget.Decision // the decision in the context after the calls
	}{
		{
			name:           "without cell every call admits and nothing is stored",
			ctx:            context.Background(),
			expectedAdmits: 10,
		},
		{
			name:           "with cell only the first call admits",
			ctx:            WithQueryShapeCell(context.Background()),
			expectedAdmits: 1,
			expectedStored: decision,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, querybudget.Decision{}, QueryBudgetDecisionFromContext(tc.ctx))
			require.Nil(t, BudgetQueryFromContext(tc.ctx))

			var admits atomic.Int64
			admit := func() querybudget.Decision {
				admits.Add(1)
				return decision
			}

			var wg sync.WaitGroup
			for range 10 {
				wg.Go(func() {
					require.Equal(t, decision, AdmitQueryBudgetOnce(tc.ctx, admit))
				})
			}
			wg.Wait()

			require.Equal(t, tc.expectedAdmits, admits.Load())
			require.Equal(t, tc.expectedStored, QueryBudgetDecisionFromContext(tc.ctx))
			require.Same(t, tc.expectedStored.Query, BudgetQueryFromContext(tc.ctx))
		})
	}
}

func TestAdmitQueryBudgetOnceRejected(t *testing.T) {
	ctx := WithQueryShapeCell(context.Background())
	rejected := querybudget.Decision{Outcome: querybudget.OutcomeRejected, RetryAfter: time.Second}

	require.Equal(t, rejected, AdmitQueryBudgetOnce(ctx, func() querybudget.Decision { return rejected }))
	// a later call of the same query gets the rejection, not a new decision
	require.Equal(t, rejected, AdmitQueryBudgetOnce(ctx, func() querybudget.Decision { return querybudget.Decision{} }))
	require.Equal(t, rejected, QueryBudgetDecisionFromContext(ctx))
	require.Nil(t, BudgetQueryFromContext(ctx))
}
