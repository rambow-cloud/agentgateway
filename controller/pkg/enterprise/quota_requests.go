package enterprise

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	kjson "sigs.k8s.io/json"
)

var (
	errQuotaNotFound   = errors.New("quota record not found")
	errQuotaForbidden  = errors.New("quota action forbidden")
	errQuotaConflict   = errors.New("quota state conflict")
	errQuotaBadRequest = errors.New("invalid quota request")
)

type QuotaDelegation struct {
	Approver     string    `json:"approver"`
	Organization string    `json:"organization"`
	Workspace    string    `json:"workspace"`
	ExpiresAt    time.Time `json:"expiresAt"`
}

type QuotaTimelineEvent struct {
	Action string    `json:"action"`
	Actor  string    `json:"actor"`
	At     time.Time `json:"at"`
	Note   string    `json:"note,omitempty"`
}

type QuotaRequest struct {
	ID              string               `json:"id"`
	IdempotencyKey  string               `json:"idempotencyKey"`
	Organization    string               `json:"organization"`
	Workspace       string               `json:"workspace"`
	Applicant       string               `json:"applicant"`
	TargetUID       string               `json:"targetUid,omitempty"`
	BudgetName      string               `json:"budgetName"`
	EntryName       string               `json:"entryName"`
	Subject         string               `json:"subject"`
	Unit            string               `json:"unit"`
	WindowLabel     string               `json:"windowLabel,omitempty"`
	BaseLimit       string               `json:"baseLimit"`
	DeltaAmount     string               `json:"deltaAmount"`
	ResourceVersion string               `json:"resourceVersion,omitempty"`
	DurationHours   int                  `json:"durationHours"`
	Reason          string               `json:"reason"`
	Status          string               `json:"status"`
	Approver        string               `json:"approver,omitempty"`
	DecisionReason  string               `json:"decisionReason,omitempty"`
	DecidedAt       *time.Time           `json:"decidedAt,omitempty"`
	ExtensionID     string               `json:"extensionId,omitempty"`
	Version         int64                `json:"version"`
	CreatedAt       time.Time            `json:"createdAt"`
	UpdatedAt       time.Time            `json:"updatedAt"`
	Timeline        []QuotaTimelineEvent `json:"timeline"`
}

type QuotaExtension struct {
	ID            string     `json:"id"`
	ApprovalID    string     `json:"approvalId"`
	RequestID     string     `json:"requestId"`
	Organization  string     `json:"organization"`
	Workspace     string     `json:"workspace"`
	TargetUID     string     `json:"targetUid,omitempty"`
	BudgetName    string     `json:"budgetName"`
	EntryName     string     `json:"entryName"`
	Subject       string     `json:"subject"`
	Unit          string     `json:"unit"`
	BaseLimit     string     `json:"baseLimit"`
	DeltaAmount   string     `json:"deltaAmount"`
	EffectiveFrom time.Time  `json:"effectiveFrom"`
	ExpiresAt     time.Time  `json:"expiresAt"`
	RevokedAt     *time.Time `json:"revokedAt,omitempty"`
	RevokedBy     string     `json:"revokedBy,omitempty"`
	RevokeReason  string     `json:"revokeReason,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
}

type quotaSubmitPayload struct {
	IdempotencyKey  string `json:"idempotencyKey"`
	Organization    string `json:"organization"`
	Workspace       string `json:"workspace"`
	TargetUID       string `json:"targetUid,omitempty"`
	BudgetName      string `json:"budgetName"`
	EntryName       string `json:"entryName"`
	Subject         string `json:"subject"`
	Unit            string `json:"unit"`
	WindowLabel     string `json:"windowLabel,omitempty"`
	BaseLimit       string `json:"baseLimit"`
	DeltaAmount     string `json:"deltaAmount"`
	ResourceVersion string `json:"resourceVersion,omitempty"`
	DurationHours   int    `json:"durationHours"`
	Reason          string `json:"reason"`
}

type quotaDecisionPayload struct {
	Decision string `json:"decision"` // "approve" | "reject"
	Reason   string `json:"reason"`
	Version  int64  `json:"version"`
}

type quotaRevokePayload struct {
	Reason string `json:"reason"`
}

// QuotaStore manages M18 personal quota requests, delegated approvals, and idempotent temporary extensions.
type QuotaStore struct {
	mu          sync.Mutex
	now         func() time.Time
	requests    map[string]*QuotaRequest
	idempotency map[string]string // applicant + "\x00" + key -> request ID
	extensions  map[string]*QuotaExtension
	byApproval  map[string]string // approvalID -> extension ID
	delegations []QuotaDelegation
}

func NewQuotaStore() *QuotaStore {
	return &QuotaStore{
		now:         func() time.Time { return time.Now().UTC() },
		requests:    map[string]*QuotaRequest{},
		idempotency: map[string]string{},
		extensions:  map[string]*QuotaExtension{},
		byApproval:  map[string]string{},
	}
}

func (s *QuotaStore) SetDelegation(d QuotaDelegation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delegations = append(s.delegations, d)
}

func (s *QuotaStore) canApproveLocked(actor, org, ws string, now time.Time) bool {
	if actor == "" {
		return false
	}
	for _, d := range s.delegations {
		if d.Approver != actor || !now.Before(d.ExpiresAt) {
			continue
		}
		if d.Organization != org {
			continue
		}
		if d.Workspace == "" || d.Workspace == ws {
			return true
		}
	}
	return false
}

func (s *QuotaStore) hasAnyDelegationLocked(actor string, now time.Time) bool {
	for _, d := range s.delegations {
		if d.Approver == actor && now.Before(d.ExpiresAt) {
			return true
		}
	}
	return false
}

func (s *QuotaStore) Submit(applicant string, in quotaSubmitPayload) (QuotaRequest, bool, error) {
	if applicant == "" || strings.TrimSpace(in.IdempotencyKey) == "" || strings.TrimSpace(in.Organization) == "" ||
		strings.TrimSpace(in.BudgetName) == "" || strings.TrimSpace(in.EntryName) == "" ||
		strings.TrimSpace(in.Reason) == "" || len(in.Reason) > 1000 ||
		in.DurationHours < 1 || in.DurationHours > 720 ||
		(in.Unit != "USD" && in.Unit != "Tokens") {
		return QuotaRequest{}, false, errQuotaBadRequest
	}
	base, err := decimal.NewFromString(strings.TrimSpace(in.BaseLimit))
	if err != nil || base.IsNegative() {
		return QuotaRequest{}, false, errQuotaBadRequest
	}
	delta, err := decimal.NewFromString(strings.TrimSpace(in.DeltaAmount))
	if err != nil || !delta.IsPositive() {
		return QuotaRequest{}, false, errQuotaBadRequest
	}
	if in.Unit == "Tokens" && (!base.Equal(base.Truncate(0)) || !delta.Equal(delta.Truncate(0))) {
		return QuotaRequest{}, false, errQuotaBadRequest
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	idemKey := applicant + "\x00" + strings.TrimSpace(in.IdempotencyKey)
	if existingID, ok := s.idempotency[idemKey]; ok {
		return cloneQuotaRequest(s.requests[existingID]), false, nil
	}
	now := s.now()
	subject := strings.TrimSpace(in.Subject)
	if subject == "" {
		subject = applicant
	}
	req := &QuotaRequest{
		ID:              uuid.NewString(),
		IdempotencyKey:  strings.TrimSpace(in.IdempotencyKey),
		Organization:    strings.TrimSpace(in.Organization),
		Workspace:       strings.TrimSpace(in.Workspace),
		Applicant:       applicant,
		TargetUID:       strings.TrimSpace(in.TargetUID),
		BudgetName:      strings.TrimSpace(in.BudgetName),
		EntryName:       strings.TrimSpace(in.EntryName),
		Subject:         subject,
		Unit:            in.Unit,
		WindowLabel:     strings.TrimSpace(in.WindowLabel),
		BaseLimit:       base.String(),
		DeltaAmount:     delta.String(),
		ResourceVersion: strings.TrimSpace(in.ResourceVersion),
		DurationHours:   in.DurationHours,
		Reason:          strings.TrimSpace(in.Reason),
		Status:          "pending",
		Version:         1,
		CreatedAt:       now,
		UpdatedAt:       now,
		Timeline: []QuotaTimelineEvent{{
			Action: "submitted",
			Actor:  applicant,
			At:     now,
			Note:   strings.TrimSpace(in.Reason),
		}},
	}
	s.requests[req.ID] = req
	s.idempotency[idemKey] = req.ID
	return cloneQuotaRequest(req), true, nil
}

func (s *QuotaStore) Withdraw(id, caller string) (QuotaRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	req, ok := s.requests[id]
	if !ok {
		return QuotaRequest{}, errQuotaNotFound
	}
	if req.Applicant != caller {
		return QuotaRequest{}, errQuotaForbidden
	}
	if req.Status != "pending" {
		return QuotaRequest{}, errQuotaConflict
	}
	now := s.now()
	req.Status = "withdrawn"
	req.Version++
	req.UpdatedAt = now
	req.Timeline = append(req.Timeline, QuotaTimelineEvent{
		Action: "withdrawn",
		Actor:  caller,
		At:     now,
	})
	return cloneQuotaRequest(req), nil
}

func (s *QuotaStore) Decide(id, approver string, in quotaDecisionPayload) (QuotaRequest, *QuotaExtension, error) {
	decision := strings.ToLower(strings.TrimSpace(in.Decision))
	if decision != "approve" && decision != "reject" {
		return QuotaRequest{}, nil, errQuotaBadRequest
	}
	reason := strings.TrimSpace(in.Reason)
	if len(reason) > 1000 || (decision == "reject" && reason == "") {
		return QuotaRequest{}, nil, errQuotaBadRequest
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	req, ok := s.requests[id]
	if !ok {
		return QuotaRequest{}, nil, errQuotaNotFound
	}
	now := s.now()
	// Enforce separation of duties and explicit unexpired scope delegation.
	if req.Applicant == approver || !s.canApproveLocked(approver, req.Organization, req.Workspace, now) {
		return QuotaRequest{}, nil, errQuotaForbidden
	}
	if req.Status != "pending" || (in.Version > 0 && req.Version != in.Version) {
		return QuotaRequest{}, nil, errQuotaConflict
	}

	req.Approver = approver
	req.DecisionReason = reason
	req.DecidedAt = &now
	req.UpdatedAt = now
	req.Version++

	var ext *QuotaExtension
	if decision == "approve" {
		req.Status = "approved"
		req.Timeline = append(req.Timeline, QuotaTimelineEvent{
			Action: "approved",
			Actor:  approver,
			At:     now,
			Note:   reason,
		})
		approvalID := "approval:" + req.ID
		if existingExtID, exists := s.byApproval[approvalID]; exists {
			copied := *s.extensions[existingExtID]
			ext = &copied
			req.ExtensionID = existingExtID
		} else {
			created := &QuotaExtension{
				ID:            uuid.NewString(),
				ApprovalID:    approvalID,
				RequestID:     req.ID,
				Organization:  req.Organization,
				Workspace:     req.Workspace,
				TargetUID:     req.TargetUID,
				BudgetName:    req.BudgetName,
				EntryName:     req.EntryName,
				Subject:       req.Subject,
				Unit:          req.Unit,
				BaseLimit:     req.BaseLimit,
				DeltaAmount:   req.DeltaAmount,
				EffectiveFrom: now,
				ExpiresAt:     now.Add(time.Duration(req.DurationHours) * time.Hour),
				CreatedAt:     now,
			}
			s.extensions[created.ID] = created
			s.byApproval[approvalID] = created.ID
			req.ExtensionID = created.ID
			req.Timeline = append(req.Timeline, QuotaTimelineEvent{
				Action: "extension_granted",
				Actor:  approver,
				At:     now,
				Note:   "expires " + created.ExpiresAt.Format(time.RFC3339),
			})
			copied := *created
			ext = &copied
		}
	} else {
		req.Status = "rejected"
		req.Timeline = append(req.Timeline, QuotaTimelineEvent{
			Action: "rejected",
			Actor:  approver,
			At:     now,
			Note:   reason,
		})
	}
	return cloneQuotaRequest(req), ext, nil
}

func (s *QuotaStore) RevokeExtension(id, actor, reason string) (QuotaExtension, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ext, ok := s.extensions[id]
	if !ok {
		return QuotaExtension{}, errQuotaNotFound
	}
	now := s.now()
	if !s.canApproveLocked(actor, ext.Organization, ext.Workspace, now) {
		return QuotaExtension{}, errQuotaForbidden
	}
	if ext.RevokedAt == nil {
		ext.RevokedAt = &now
		ext.RevokedBy = actor
		ext.RevokeReason = strings.TrimSpace(reason)
		if req, ok := s.requests[ext.RequestID]; ok {
			req.UpdatedAt = now
			req.Timeline = append(req.Timeline, QuotaTimelineEvent{
				Action: "extension_revoked",
				Actor:  actor,
				At:     now,
				Note:   ext.RevokeReason,
			})
		}
	}
	return *ext, nil
}

func (s *QuotaStore) ListForCaller(caller string) (mine []QuotaRequest, inbox []QuotaRequest, extensions []QuotaExtension, canApprove bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	canApprove = s.hasAnyDelegationLocked(caller, now)
	mine = []QuotaRequest{}
	inbox = []QuotaRequest{}
	extensions = []QuotaExtension{}

	for _, req := range s.requests {
		if req.Applicant == caller {
			mine = append(mine, cloneQuotaRequest(req))
		}
		if req.Applicant != caller && s.canApproveLocked(caller, req.Organization, req.Workspace, now) {
			inbox = append(inbox, cloneQuotaRequest(req))
		}
	}
	for _, ext := range s.extensions {
		req := s.requests[ext.RequestID]
		if (req != nil && req.Applicant == caller) || s.canApproveLocked(caller, ext.Organization, ext.Workspace, now) {
			extensions = append(extensions, *ext)
		}
	}
	sort.Slice(mine, func(i, j int) bool { return mine[i].CreatedAt.After(mine[j].CreatedAt) })
	sort.Slice(inbox, func(i, j int) bool { return inbox[i].CreatedAt.After(inbox[j].CreatedAt) })
	sort.Slice(extensions, func(i, j int) bool { return extensions[i].CreatedAt.After(extensions[j].CreatedAt) })
	return mine, inbox, extensions, canApprove
}

func cloneQuotaRequest(r *QuotaRequest) QuotaRequest {
	out := *r
	out.Timeline = append([]QuotaTimelineEvent(nil), r.Timeline...)
	return out
}

func (a API) quotaRequests(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	_ = ctx
	if !a.CostManagement || a.Quota == nil || a.caller.user == "" {
		http.Error(w, "Quota requests unavailable", http.StatusForbidden)
		return
	}
	actor := a.caller.actor.sub
	if actor == "" {
		actor = a.caller.user
	}

	path := r.URL.Path
	switch {
	case path == "/api/costs/quota-requests" && r.Method == http.MethodGet:
		mine, inbox, extensions, canApprove := a.Quota.ListForCaller(actor)
		respond(w, fields{
			"actor":      actor,
			"canApprove": canApprove,
			"mine":       mine,
			"inbox":      inbox,
			"extensions": extensions,
		})
		return

	case path == "/api/costs/quota-requests" && r.Method == http.MethodPost:
		var payload quotaSubmitPayload
		if !decodeQuotaBody(w, r, &payload) {
			return
		}
		req, created, err := a.Quota.Submit(actor, payload)
		if err != nil {
			writeQuotaError(w, err)
			return
		}
		if created {
			w.WriteHeader(http.StatusCreated)
		}
		respond(w, req)
		return

	case strings.HasPrefix(path, "/api/costs/quota-requests/") && r.Method == http.MethodPost:
		rest := strings.TrimPrefix(path, "/api/costs/quota-requests/")
		id, action, ok := strings.Cut(rest, "/")
		if !ok || id == "" {
			http.NotFound(w, r)
			return
		}
		switch action {
		case "withdraw":
			req, err := a.Quota.Withdraw(id, actor)
			if err != nil {
				writeQuotaError(w, err)
				return
			}
			respond(w, req)
			return
		case "decide":
			var payload quotaDecisionPayload
			if !decodeQuotaBody(w, r, &payload) {
				return
			}
			req, ext, err := a.Quota.Decide(id, actor, payload)
			if err != nil {
				writeQuotaError(w, err)
				return
			}
			respond(w, fields{"request": req, "extension": ext})
			return
		}

	case strings.HasPrefix(path, "/api/costs/quota-extensions/") && strings.HasSuffix(path, "/revoke") && r.Method == http.MethodPost:
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/api/costs/quota-extensions/"), "/revoke")
		var payload quotaRevokePayload
		if !decodeQuotaBody(w, r, &payload) {
			return
		}
		ext, err := a.Quota.RevokeExtension(id, actor, payload.Reason)
		if err != nil {
			writeQuotaError(w, err)
			return
		}
		respond(w, ext)
		return
	}
	http.NotFound(w, r)
}

func decodeQuotaBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
	problems, decode := kjson.UnmarshalStrict(body, dst)
	if err != nil || decode != nil || len(problems) != 0 {
		http.Error(w, "Invalid quota payload", http.StatusBadRequest)
		return false
	}
	return true
}

func writeQuotaError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errQuotaBadRequest):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, errQuotaForbidden):
		http.Error(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, errQuotaNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, errQuotaConflict):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, "Quota service error", http.StatusInternalServerError)
	}
}
