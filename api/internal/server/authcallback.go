package server

import (
	"errors"
	"html/template"
	"net/http"

	regularrp "github.com/catalystcommunity/linkkeys/sdks/regular-rp/go"
	log "github.com/sirupsen/logrus"

	"github.com/catalystcommunity/firepit/api/internal/csilservices"
)

// handleAuthCallback implements /auth/callback (PLANDOC.md §3, §5) — the
// one step of the linkkeys login flow that can't be a CSIL-RPC op: the IDP
// sends the browser here with a form POST (post-quantum tokens are too large
// for a URL), never a CSIL-RPC envelope. An IDP from before the post-quantum
// release still uses a GET query; the SDK accepts both for now.
//
// The POST is cross-site, so it carries no SameSite=Lax cookie. This handler
// needs none: the login nonce is inside the assertion.
// Everything else (decrypt-token -> verify-assertion -> best-effort
// userinfo-fetch -> upsert users row -> mint a session) is
// csilservices.CompleteLogin — this handler is deliberately thin: extract the
// token, call it, translate the result into a Set-Cookie + redirect or
// an HTTP error.
//
// This is registered directly on Server.Handler()'s mux (server.go) as the
// one addition to existing server wiring B2 makes; everything else about
// the login flow lives in the two files this package/task owns
// (csilservices/auth.go, this file).
func (s *Server) handleAuthCallback(w http.ResponseWriter, r *http.Request) {
	encryptedToken, err := regularrp.CallbackEncryptedToken(r)
	if err != nil {
		log.WithError(err).Info("auth callback: bad request")
		http.Error(w, "missing or malformed encrypted_token", http.StatusBadRequest)
		return
	}

	pki := csilservices.BuildPKIClient(s.cfg)
	if pki == nil {
		log.Error("auth callback: linkkeys RP is not configured")
		http.Error(w, "linkkeys RP is not configured", http.StatusInternalServerError)
		return
	}

	result, err := csilservices.CompleteLogin(r.Context(), s.store, pki, csilservices.NewLoginOptions(s.cfg),
		r.URL.Query().Get(csilservices.CallbackDomainParam), encryptedToken)
	if err != nil {
		status, msg := authCallbackErrorResponse(err)
		log.WithError(err).Info("auth callback failed")
		writeLoginError(w, status, msg)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    result.RawToken,
		Path:     "/",
		Expires:  result.Session.ExpiresAt,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})

	redirectTo := s.cfg.PostLoginRedirectURL
	if redirectTo == "" {
		redirectTo = "/"
	}
	http.Redirect(w, r, redirectTo, http.StatusSeeOther)
}

// loginErrorPage is what a person sees when the sign-in is refused. The
// browser is on this URL after a form POST from the IDP, so the SPA is not
// loaded.
var loginErrorPage = template.Must(template.New("login-error").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Sign-in failed</title>
<style>:root{color-scheme:light dark}body{font:1rem/1.5 system-ui,sans-serif;max-width:36rem;margin:15vh auto;padding:0 1.25rem}</style>
</head><body><h1>Sign-in failed</h1><p>{{.}}</p><p><a href="/login">Try again</a> or <a href="/">read without an account</a>.</p></body></html>
`))

func writeLoginError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = loginErrorPage.Execute(w, msg)
}

// authCallbackErrorResponse maps a CompleteLogin failure to an HTTP status +
// safe-to-show message: an *AppError's Code names an EXPECTED failure mode
// (bad token, bad nonce, expired assertion, ...) that's fine to surface
// verbatim; any other error is an unexpected internal failure whose detail
// stays server-side-only (already logged by the caller), matching the same
// "typed failures are opt-in, everything else is opaque" contract
// the dispatcher enforces for CSIL operations.
func authCallbackErrorResponse(err error) (int, string) {
	var appErr *csilservices.AppError
	if errors.As(err, &appErr) {
		switch appErr.Code {
		case csilservices.CodeUnauthenticated:
			return http.StatusUnauthorized, appErr.Message
		case csilservices.CodeForbidden:
			return http.StatusForbidden, appErr.Message
		case csilservices.CodeValidation:
			return http.StatusBadRequest, appErr.Message
		default:
			return http.StatusInternalServerError, "internal error"
		}
	}
	return http.StatusInternalServerError, "internal error"
}
