package enterprise

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestQuotaRequestLifecycleAndSeparationOfDuties(t *testing.T) {
	store := NewQuotaStore()
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }

	// Delegate approval for acme/ml only to bob (unexpired) and expired to carol.
	store.SetDelegation(QuotaDelegation{
		Approver:     "bob",
		Organization: "acme",
		Workspace:    "ml",
		ExpiresAt:    now.Add(24 * time.Hour),
	})
	store.SetDelegation(QuotaDelegation{
		Approver:     "carol",
		Organization: "acme",
		Workspace:    "ml",
		ExpiresAt:    now.Add(-time.Minute),
	})
	// Even if alice has delegation for acme/ml, she cannot approve her own request.
	store.SetDelegation(QuotaDelegation{
		Approver:     "alice",
		Organization: "acme",
		Workspace:    "ml",
		ExpiresAt:    now.Add(24 * time.Hour),
	})

	payload := quotaSubmitPayload{
		IdempotencyKey: "req-1",
		Organization:   "acme",
		Workspace:      "ml",
		BudgetName:     "team-monthly",
		EntryName:      "usd-cap",
		Subject:        "user=alice",
		Unit:           "USD",
		BaseLimit:      "100",
		DeltaAmount:    "20",
		DurationHours:  48,
		Reason:         "Evaluation spike",
	}

	req, created, err := store.Submit("alice", payload)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, "pending", req.Status)

	// Idempotent replay returns same request without duplicating.
	dup, created2, err := store.Submit("alice", payload)
	require.NoError(t, err)
	require.False(t, created2)
	require.Equal(t, req.ID, dup.ID)

	// Self-approval denied
	_, _, err = store.Decide(req.ID, "alice", quotaDecisionPayload{Decision: "approve", Version: 1})
	require.ErrorIs(t, err, errQuotaForbidden)

	// Expired delegation denied
	_, _, err = store.Decide(req.ID, "carol", quotaDecisionPayload{Decision: "approve", Version: 1})
	require.ErrorIs(t, err, errQuotaForbidden)

	// Undelegated user / admin without delegation denied
	_, _, err = store.Decide(req.ID, "global-admin", quotaDecisionPayload{Decision: "approve", Version: 1})
	require.ErrorIs(t, err, errQuotaForbidden)
	mine, inbox, exts, canApprove := store.ListForCaller("global-admin")
	require.False(t, canApprove)
	require.Empty(t, mine)
	require.Empty(t, inbox)
	require.Empty(t, exts)

	// Bob approves -> creates temporary extension
	approved, ext, err := store.Decide(req.ID, "bob", quotaDecisionPayload{
		Decision: "approve",
		Reason:   "Approved for benchmark",
		Version:  1,
	})
	require.NoError(t, err)
	require.Equal(t, "approved", approved.Status)
	require.NotNil(t, ext)
	require.Equal(t, "20", ext.DeltaAmount)
	require.Equal(t, now.Add(48*time.Hour), ext.ExpiresAt)

	// Withdrawing an already-approved request fails with conflict
	_, err = store.Withdraw(req.ID, "alice")
	require.ErrorIs(t, err, errQuotaConflict)

	// Revoking extension is authorized and idempotent
	revoked, err := store.RevokeExtension(ext.ID, "bob", "Benchmark finished early")
	require.NoError(t, err)
	require.NotNil(t, revoked.RevokedAt)
	revokedAgain, err := store.RevokeExtension(ext.ID, "bob", "repeat")
	require.NoError(t, err)
	require.Equal(t, revoked.RevokedAt, revokedAgain.RevokedAt)
}

func TestQuotaConcurrentDecisionAndHTTP(t *testing.T) {
	store := NewQuotaStore()
	now := time.Now().UTC()
	store.SetDelegation(QuotaDelegation{Approver: "bob", Organization: "acme", Workspace: "", ExpiresAt: now.Add(time.Hour)})
	store.SetDelegation(QuotaDelegation{Approver: "dave", Organization: "acme", Workspace: "", ExpiresAt: now.Add(time.Hour)})

	req, _, err := store.Submit("alice", quotaSubmitPayload{
		IdempotencyKey: "race-1",
		Organization:   "acme",
		Workspace:      "core",
		BudgetName:     "tokens",
		EntryName:      "daily",
		Unit:           "Tokens",
		BaseLimit:      "1000",
		DeltaAmount:    "500",
		DurationHours:  12,
		Reason:         "Load test",
	})
	require.NoError(t, err)

	var successes atomic.Int32
	var wg sync.WaitGroup
	for _, actor := range []string{"bob", "dave"} {
		wg.Add(1)
		go func(approver string) {
			defer wg.Done()
			if _, _, err := store.Decide(req.ID, approver, quotaDecisionPayload{
				Decision: "approve",
				Reason:   "ok",
				Version:  1,
			}); err == nil {
				successes.Add(1)
			}
		}(actor)
	}
	wg.Wait()
	require.Equal(t, int32(1), successes.Load())

	// Exercise HTTP API submit + withdraw
	api := API{
		CostManagement: true,
		Quota:          store,
		caller:         subject{user: "alice", actor: directoryActor{sub: "alice"}},
	}
	body := `{"idempotencyKey":"http-1","organization":"acme","workspace":"core","budgetName":"b","entryName":"e","unit":"USD","baseLimit":"10","deltaAmount":"5","durationHours":6,"reason":"need headroom"}`
	w := httptest.NewRecorder()
	api.quotaRequests(t.Context(), w, httptest.NewRequest(http.MethodPost, "/api/costs/quota-requests", strings.NewReader(body)))
	require.Equal(t, http.StatusCreated, w.Code)
	var created QuotaRequest
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))

	w2 := httptest.NewRecorder()
	api.quotaRequests(t.Context(), w2, httptest.NewRequest(http.MethodPost, "/api/costs/quota-requests/"+created.ID+"/withdraw", nil))
	require.Equal(t, http.StatusOK, w2.Code)
	require.Contains(t, w2.Body.String(), `"status":"withdrawn"`)
}
