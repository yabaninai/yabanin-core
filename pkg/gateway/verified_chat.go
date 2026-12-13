package cli

import (
	"context"
	"errors"
	"net/http"
	"strings"

	apierrors "github.com/reireirei/yabanin/pkg/errors"
	"github.com/reireirei/yabanin/pkg/pipeline/llmjudge"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/router"
	"github.com/reireirei/yabanin/pkg/upstream"
	"github.com/reireirei/yabanin/pkg/verifiedchat"
)

// Policy compilation precedes verified registry setup. A verified gateway
// must never give a policy step access to the original pool or global key.
func (gw *gateway) policyJudgeClient() llmjudge.JudgeClient {
	if gw.cfg.VerifiedChatOnly {
		return disabledChatJudge{}
	}
	return gw.newBudgetedJudgeClient(gatewayJudgeModels{gw: gw}, gatewayJudgeKeys{gw: gw})
}

type disabledChatJudge struct{}

func (disabledChatJudge) JudgeChat(context.Context, llmjudge.ChatRequest) (llmjudge.ChatResponse, error) {
	return llmjudge.ChatResponse{}, errors.New("policy judge disabled in verified chat mode")
}

func (gw *gateway) configureVerifiedChat(w *gatewayWiring) error {
	if !gw.cfg.VerifiedChatOnly {
		return nil
	}
	if w.adminStore == nil || w.enc == nil {
		return errors.New("verified chat requires an encrypted database registry")
	}
	gw.useVerifiedRegistry(w.adminStore)
	return nil
}

func (gw *gateway) useVerifiedRegistry(store verifiedchat.Reader) {
	reg := &verifiedchat.Registry{Store: store, Config: gw.cfg}
	gw.verified = reg
	gw.res = reg
	gw.models = verifiedModelLister{reg}
	gw.unknownModelPolicy = "reject"
	gw.fallback = router.NewFallbackExecutor(reg, 3, gw.log)
	gw.pool = upstream.NewPinnedPool(gatewayUpstreamOptions(gw.cfg))
	// An explicit verified binding owns its credential and target. Never let
	// legacy overrides, cache entries or reasoning defaults substitute either.
	gw.orgCreds, gw.credPool, gw.orgCredsProbe = nil, nil, nil
	gw.retryPolicy.MaxAttempts = 1
	gw.shadow, gw.judge = nil, nil
	gw.cache, gw.tierRouter, gw.ruleStore, gw.effortModels = nil, nil, nil, nil
}

type verifiedModelLister struct{ registry *verifiedchat.Registry }

func (l verifiedModelLister) ListEnabledModels(ctx context.Context) ([]modelEntry, error) {
	rows, err := l.registry.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]modelEntry, 0, len(rows))
	for _, m := range rows {
		entry := modelEntry{ID: m.ModelName, Provider: m.Provider, CreatedAt: m.CreatedAt, DisplayName: m.DisplayName}
		if m.Alias != "" {
			entry.ID, entry.AliasOf = m.Alias, m.ModelName
		}
		out = append(out, entry)
	}
	return out, nil
}

func verifiedScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		org := r.Header.Get("X-Org-Id")
		path := r.URL.Path
		chat := r.Method == http.MethodPost && path == "/v1/chat/completions"
		models := r.Method == http.MethodGet && (path == "/v1/models" || strings.HasPrefix(path, "/v1/models/"))
		if org == "" || (!chat && !models) {
			apierrors.Write(w, http.StatusForbidden, apierrors.ErrorCodePermissionDenied, "verified chat requires scoped model access")
			return
		}
		next.ServeHTTP(w, r.WithContext(verifiedchat.WithScope(r.Context(), org)))
	})
}

func (gw *gateway) checkVerified(ctx context.Context, id candidateIdentity, info resolver.ModelInfo) gateResult {
	ok, err := gw.verified.Check(ctx, id.OrgID, info)
	if err != nil {
		return gateResult{Outcome: gateUnavailable, Status: http.StatusServiceUnavailable, ErrType: "model_registry_unavailable", Message: "model registry temporarily unavailable"}
	}
	if !ok {
		return gateResult{Outcome: gateDenied, Status: http.StatusForbidden, ErrType: apierrors.ErrorCodePermissionDenied, Message: "chat binding is not verified"}
	}
	return gateResult{Outcome: gateAllowed}
}
