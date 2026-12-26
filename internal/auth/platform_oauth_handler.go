package auth

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"

	"github.com/go-chi/chi/v5"
)

// HandlePlatformOAuthProviders — GET /platform/auth/oauth-providers.
// Lists the configured providers so the console shows only the buttons that
// work. Public (no auth); cheap and cacheable.
func HandlePlatformOAuthProviders(svc *PlatformAuthService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		names := svc.PlatformOAuthProviderNames()
		sort.Strings(names)
		if names == nil {
			names = []string{}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=60")
		_ = json.NewEncoder(w).Encode(map[string][]string{"providers": names})
	}
}

// HandlePlatformOAuthRedirect — GET /platform/auth/oauth/{provider}.
// Starts the flow: build the signed-state authorize URL and 302 to the
// provider. On a misconfigured/unknown provider, bounce to the console
// login with an error rather than showing a bare page.
func HandlePlatformOAuthRedirect(svc *PlatformAuthService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		provider := chi.URLParam(r, "provider")
		authURL, err := svc.BuildOAuthAuthorizeURL(provider)
		if err != nil {
			svc.redirectOAuthError(w, r, "oauth_unavailable", "This sign-in method is not available.")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, authURL, http.StatusFound)
	}
}

// HandlePlatformOAuthCallback — GET /platform/auth/oauth/{provider}/callback.
// The provider redirects here; we verify the state, complete sign-in, and
// hand the session (or an error) back to the console in the URL fragment —
// same shape as the SSO callback, so the token never reaches a server log.
func HandlePlatformOAuthCallback(svc *PlatformAuthService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		provider := chi.URLParam(r, "provider")
		q := r.URL.Query()
		if q.Get("error") != "" {
			// User declined at the provider.
			svc.redirectOAuthError(w, r, "oauth_denied", "Sign-in was cancelled.")
			return
		}
		code := q.Get("code")
		stateProvider, err := svc.verifyOAuthState(q.Get("state"))
		if err != nil || stateProvider != provider || code == "" {
			svc.redirectOAuthError(w, r, "oauth_state", "This sign-in link has expired — please try again.")
			return
		}
		resp, err := svc.CompleteOAuthSignIn(r.Context(), provider, code)
		if err != nil {
			code, msg := platformOAuthError(err)
			svc.redirectOAuthError(w, r, code, msg)
			return
		}
		svc.redirectOAuthSuccess(w, r, resp)
	}
}

// platformOAuthError maps a sign-in error to a (code, message) for the
// console login page.
func platformOAuthError(err error) (code, msg string) {
	switch {
	case errors.Is(err, ErrOAuthAccountExists):
		return "account_exists", ErrOAuthAccountExists.Error()
	case errors.Is(err, ErrOAuthMFARequired):
		return "mfa_required", ErrOAuthMFARequired.Error()
	case errors.Is(err, ErrAccountSuspended):
		return "suspended", "This account has been suspended."
	case errors.Is(err, ErrOAuthNoEmail):
		return "no_email", ErrOAuthNoEmail.Error()
	}
	var wl *WaitlistError
	if errors.As(err, &wl) {
		return "waitlist", "You're on the waitlist — we'll email you when your account is ready."
	}
	slog.Error("platform oauth callback failed", "error", err)
	return "oauth_failed", "Sign-in failed — please try again."
}

func (s *PlatformAuthService) redirectOAuthSuccess(w http.ResponseWriter, r *http.Request, resp *PlatformAuthResponse) {
	u, err := url.Parse(s.oauth.consoleURL + "/login")
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	frag := url.Values{
		"access_token": {resp.AccessToken},
		"token_type":   {"bearer"},
		"expires_in":   {strconv.Itoa(resp.ExpiresIn)},
		"oauth":        {"1"},
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, u.String()+"#"+frag.Encode(), http.StatusFound)
}

func (s *PlatformAuthService) redirectOAuthError(w http.ResponseWriter, r *http.Request, code, msg string) {
	base := "/login"
	if s.oauth != nil {
		base = s.oauth.consoleURL + "/login"
	}
	u, err := url.Parse(base)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	frag := url.Values{"oauth_error": {code}, "oauth_error_msg": {msg}}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, u.String()+"#"+frag.Encode(), http.StatusFound)
}
