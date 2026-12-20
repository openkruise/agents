/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package githubchatagent

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"golang.org/x/oauth2"

	"github.com/openkruise/agents/pkg/identity/identityapi"
	"github.com/openkruise/agents/pkg/identity/oidc"
	"github.com/openkruise/agents/pkg/identity/sdk"
)

const (
	loginCookie   = "__Host-github-chat-agent-login"
	sessionCookie = "__Host-github-chat-agent-session"
)

type login struct {
	nonce, verifier string
	expires         time.Time
}

type session struct {
	user                            sdk.UserSession
	csrf, message, authorizationURL string
	expires                         time.Time
	ctx                             context.Context
	cancel                          context.CancelFunc
	busy                            bool
	turn                            chatTurn
}

func setCookie(w http.ResponseWriter, name, value string, expires time.Time) {
	maxAge := int(time.Until(expires).Seconds())
	if value == "" {
		maxAge = -1
	}
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: maxAge, Expires: expires})
}

func equal(a, b string) bool { return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func (a *app) pruneLocked() {
	now := time.Now()
	for key, l := range a.logins {
		if !l.expires.After(now) {
			delete(a.logins, key)
		}
	}
	for id, s := range a.sessions {
		if !s.expires.After(now) {
			a.removeSessionLocked(id)
		}
	}
}

func (a *app) removeSessionLocked(id string) {
	if s := a.sessions[id]; s != nil {
		s.cancel()
		delete(a.sessions, id)
		a.sdk.ClearUserSession(id)
	}
}

func (a *app) getSession(r *http.Request) *session {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneLocked()
	return a.sessions[c.Value]
}

func (a *app) startLogin(w http.ResponseWriter, r *http.Request) {
	state, nonce, verifier := rand.Text(), rand.Text(), oauth2.GenerateVerifier()
	expires := time.Now().Add(5 * time.Minute)
	a.mu.Lock()
	a.pruneLocked()
	if len(a.logins) >= 1024 {
		a.mu.Unlock()
		http.Error(w, "登录请求过多", http.StatusServiceUnavailable)
		return
	}
	a.logins[state] = login{nonce: nonce, verifier: verifier, expires: expires}
	a.mu.Unlock()
	setCookie(w, loginCookie, state, expires)
	http.Redirect(w, r, a.oauth.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("nonce", nonce)), http.StatusFound)
}

func (a *app) verifyIDToken(ctx context.Context, raw, nonce string) (time.Time, error) {
	if raw == "" || len(raw) > 16<<10 {
		return time.Time{}, errors.New("invalid ID token size")
	}
	token, err := jwt.ParseSigned(raw, oidc.SignatureAlgorithms)
	if err != nil || len(token.Headers) != 1 {
		return time.Time{}, errors.New("invalid ID token signature format")
	}
	keys, err := oidc.LoadKeySet(ctx, a.http, a.jwks, 1<<20)
	if err != nil {
		return time.Time{}, err
	}
	key, err := oidc.KeyFor(keys, token.Headers[0])
	if err != nil {
		return time.Time{}, err
	}
	var claims struct {
		jwt.Claims
		Nonce string `json:"nonce"`
		AZP   string `json:"azp"`
	}
	if err := token.Claims(key.Key, &claims); err != nil {
		return time.Time{}, errors.New("ID token signature verification failed")
	}
	now := time.Now()
	if claims.Subject == "" || claims.Expiry == nil || claims.IssuedAt == nil || !slices.Contains(claims.Audience, a.cfg.ClientID) || !equal(claims.Nonce, nonce) || !claims.Expiry.Time().After(now) || (claims.AZP != "" && claims.AZP != a.cfg.ClientID) || (len(claims.Audience) > 1 && claims.AZP != a.cfg.ClientID) {
		return time.Time{}, errors.New("invalid ID token claims")
	}
	if err := claims.ValidateWithLeeway(jwt.Expected{Issuer: a.cfg.Issuer, Time: now}, 30*time.Second); err != nil {
		return time.Time{}, errors.New("ID token claims validation failed")
	}
	return claims.Expiry.Time(), nil
}

func (a *app) callback(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	state := query.Get("state")
	c, err := r.Cookie(loginCookie)
	if err != nil || !equal(c.Value, state) {
		http.Error(w, "登录状态不匹配", http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	l, ok := a.logins[state]
	delete(a.logins, state)
	a.mu.Unlock()
	setCookie(w, loginCookie, "", time.Unix(1, 0))
	if !ok || !l.expires.After(time.Now()) || query.Get("error") != "" || query.Get("code") == "" {
		http.Error(w, "登录失效或被拒绝", http.StatusBadRequest)
		return
	}
	ctx := context.WithValue(r.Context(), oauth2.HTTPClient, a.http)
	token, err := a.oauth.Exchange(ctx, query.Get("code"), oauth2.VerifierOption(l.verifier))
	if err != nil {
		http.Error(w, "登录交换失败", http.StatusBadGateway)
		return
	}
	raw, _ := token.Extra("id_token").(string)
	expiry, err := a.verifyIDToken(ctx, raw, l.nonce)
	if err != nil {
		http.Error(w, "用户身份验证失败", http.StatusUnauthorized)
		return
	}
	id := rand.Text()
	sctx, cancel := context.WithDeadline(a.ctx, expiry)
	s := &session{user: sdk.UserSession{ID: id, IDToken: identityapi.Sensitive(raw)}, csrf: rand.Text(), expires: expiry, ctx: sctx, cancel: cancel}
	a.mu.Lock()
	a.pruneLocked()
	if len(a.sessions) >= 1024 {
		a.mu.Unlock()
		cancel()
		http.Error(w, "会话过多", http.StatusServiceUnavailable)
		return
	}
	if old, err := r.Cookie(sessionCookie); err == nil {
		a.removeSessionLocked(old.Value)
	}
	a.sessions[id] = s
	a.mu.Unlock()
	setCookie(w, sessionCookie, id, expiry)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *app) validPost(w http.ResponseWriter, r *http.Request) *session {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	s := a.getSession(r)
	if s == nil || r.Header.Get("Origin") != a.cfg.Origin || r.ParseForm() != nil || !equal(r.PostForm.Get("csrf"), s.csrf) {
		http.Error(w, "请求被拒绝", http.StatusForbidden)
		return nil
	}
	return s
}

func (a *app) logout(w http.ResponseWriter, r *http.Request) {
	s := a.validPost(w, r)
	if s == nil {
		return
	}
	a.mu.Lock()
	a.removeSessionLocked(s.user.ID)
	a.mu.Unlock()
	setCookie(w, sessionCookie, "", time.Unix(1, 0))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
