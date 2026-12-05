package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fritz/internal/authstore"
	"fritz/internal/brand"
	"fritz/internal/config"
	"fritz/internal/openaicodex"
	"fritz/internal/provider"
)

const refreshLeadTime = time.Minute

var errSkipStoreWrite = errors.New("skip auth store write")

type Resolver struct {
	Store          authstore.Store
	Now            func() time.Time
	RefreshCodexFn func(context.Context, openaicodex.OAuthConfig, string, string) (authstore.OAuthCredential, error)
}

func NewResolver(store authstore.Store) Resolver {
	return Resolver{
		Store:          store,
		Now:            func() time.Time { return time.Now().UTC() },
		RefreshCodexFn: openaicodex.RefreshAccessToken,
	}
}

func (r Resolver) Resolve(ctx context.Context, cfg config.Runtime) (provider.RequestAuth, error) {
	switch cfg.Provider {
	case provider.Gemini:
		if !cfg.HasGeminiAPIKey() {
			return provider.RequestAuth{}, errors.New("missing GEMINI_API_KEY")
		}
		return provider.RequestAuth{APIKey: cfg.GeminiAPIKey}, nil
	case provider.OpenAICodex:
		if r.Store == nil {
			return provider.RequestAuth{}, errors.New("missing auth store")
		}
		current, ok, err := r.Store.Get(provider.OpenAICodex)
		if err != nil {
			return provider.RequestAuth{}, err
		}
		if !ok || current.OAuth == nil {
			return provider.RequestAuth{}, fmt.Errorf("missing openai-codex auth; run `%s auth login openai-codex`", brand.CLIName)
		}
		if !r.needsRefresh(current.OAuth.ExpiresAt) {
			return codexRequestAuth(*current.OAuth, cfg), nil
		}
		if r.RefreshCodexFn == nil {
			return provider.RequestAuth{}, errors.New("missing openai-codex refresher")
		}
		refreshed, refreshErr := r.RefreshCodexFn(ctx, openaicodex.OAuthConfigFromRuntime(cfg), current.OAuth.RefreshToken, current.OAuth.AccountID)
		if refreshErr != nil {
			// A concurrent refresher may have rotated the refresh token and persisted a fresh credential.
			if latest, latestOK, getErr := r.Store.Get(provider.OpenAICodex); getErr == nil && latestOK && latest.OAuth != nil && !r.needsRefresh(latest.OAuth.ExpiresAt) {
				return codexRequestAuth(*latest.OAuth, cfg), nil
			}
			return provider.RequestAuth{}, fmt.Errorf("openai-codex auth refresh failed: %w", refreshErr)
		}
		if strings.TrimSpace(refreshed.RefreshToken) == "" {
			refreshed.RefreshToken = current.OAuth.RefreshToken
		}
		if strings.TrimSpace(refreshed.AccountID) == "" {
			refreshed.AccountID = current.OAuth.AccountID
		}

		var resolved provider.RequestAuth
		err = r.Store.Update(provider.OpenAICodex, func(latest authstore.Credential, latestOK bool) (authstore.Credential, bool, error) {
			if !latestOK || latest.OAuth == nil {
				return authstore.Credential{}, false, fmt.Errorf("missing openai-codex auth; run `%s auth login openai-codex`", brand.CLIName)
			}
			if !r.needsRefresh(latest.OAuth.ExpiresAt) && !refreshed.ExpiresAt.After(latest.OAuth.ExpiresAt) {
				resolved = codexRequestAuth(*latest.OAuth, cfg)
				return authstore.Credential{}, false, errSkipStoreWrite
			}
			next := latest
			oauthCopy := refreshed
			next.OAuth = &oauthCopy
			next.UpdatedAt = r.now()
			resolved = codexRequestAuth(oauthCopy, cfg)
			return next, true, nil
		})
		if err != nil && !errors.Is(err, errSkipStoreWrite) {
			return provider.RequestAuth{}, err
		}
		return resolved, nil
	default:
		return provider.RequestAuth{}, fmt.Errorf("unsupported provider %q", cfg.Provider)
	}
}

func codexRequestAuth(oauth authstore.OAuthCredential, cfg config.Runtime) provider.RequestAuth {
	return provider.RequestAuth{
		BearerToken: oauth.AccessToken,
		AccountID:   oauth.AccountID,
		Headers: map[string]string{
			"chatgpt-account-id": oauth.AccountID,
			"originator":         cfg.OpenAICodexOriginator,
			"OpenAI-Beta":        "responses=experimental",
		},
	}
}

func (r Resolver) needsRefresh(expiresAt time.Time) bool {
	return !expiresAt.After(r.now().Add(refreshLeadTime))
}

func (r Resolver) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}
