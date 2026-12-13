package authn

import (
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-webauthn/webauthn/protocol"
	"golang.org/x/time/rate"

	"github.com/signalridge/armari/internal/platform/errs"
)

// Handler returns an http.Handler serving /auth/* owner passkey login, registration,
// bootstrap link redemption, session status, and logout endpoints.
func (s *OwnerAuthService) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/login", s.handleLoginPage)
	mux.HandleFunc("GET /auth/auth.js", s.handleAuthScript)
	mux.HandleFunc("GET /auth/auth.css", s.handleAuthStyle)
	mux.HandleFunc("GET /auth/bootstrap", s.handleBootstrapPage)
	mux.HandleFunc("POST /auth/bootstrap", s.handleBootstrapRedeem)
	mux.HandleFunc("GET /auth/session", s.handleSessionStatus)
	mux.HandleFunc("POST /auth/logout", s.handleLogout)
	mux.HandleFunc("POST /auth/passkey/register/begin", s.handleRegisterBegin)
	mux.HandleFunc("POST /auth/passkey/register/finish", s.handleRegisterFinish)
	mux.HandleFunc("POST /auth/passkey/login/begin", s.handleLoginBegin)
	mux.HandleFunc("POST /auth/passkey/login/finish", s.handleLoginFinish)
	mux.HandleFunc("POST /auth/passkey/reauth/begin", s.handleReauthBegin)
	mux.HandleFunc("POST /auth/passkey/reauth/finish", s.handleReauthFinish)
	return mux
}

// sanitizeNextPath validates that next is a safe relative same-origin path
// starting with a single "/" (rejecting protocol-relative "//", backslashes, or
// absolute URLs to prevent open redirects).
func sanitizeNextPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.ContainsAny(s, "\\\r\n") {
		return "/"
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return "/"
	}
	return u.RequestURI()
}

func (s *OwnerAuthService) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	next := sanitizeNextPath(r.URL.Query().Get("next"))
	setSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, authPageHead+`<body data-mode="login" data-next="%s"><main class="card">`+
		`<h1>Armari Owner Login</h1>`+
		`<p id="status" class="status" role="status">Sign in with your registered passkey to continue.</p>`+
		`<div class="actions"><button id="passkey-login" type="button" class="primary">Sign in with Passkey</button></div>`+
		`<footer>armari is free software under <a href="%s" target="_blank" rel="noopener noreferrer">AGPL-3.0-or-later (Source code)</a>.</footer>`+
		`</main><script src="/auth/auth.js" defer></script></body></html>`,
		html.EscapeString(next),
		html.EscapeString(s.sourceURL))
}

// authPageHead opens the owner login and bootstrap pages. The stylesheet is a same-origin file
// (/auth/auth.css) because the page CSP (default-src 'self') blocks inline styles.
const authPageHead = `<!doctype html><html><head><meta charset="utf-8">` +
	`<meta name="viewport" content="width=device-width, initial-scale=1">` +
	`<meta name="color-scheme" content="light dark">` +
	`<title>Armari Owner Login</title><link rel="stylesheet" href="/auth/auth.css"></head>`

func (s *OwnerAuthService) handleAuthStyle(w http.ResponseWriter, _ *http.Request) {
	setSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(ownerAuthCSS))
}

func (s *OwnerAuthService) handleAuthScript(w http.ResponseWriter, _ *http.Request) {
	setSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(ownerAuthClientJS))
}

func (s *OwnerAuthService) handleBootstrapPage(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimSpace(r.URL.Query().Get("token"))
	next := sanitizeNextPath(r.URL.Query().Get("next"))
	setSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, authPageHead+`<body data-mode="bootstrap" data-next="%s"><main class="card">`+
		`<h1>Armari Owner Bootstrap Login</h1>`+
		`<p id="status" class="status" role="status"></p>`+
		`<form id="bootstrap-form" class="actions" method="POST" action="/auth/bootstrap"><input type="hidden" name="token" value="%s">`+
		`<button type="submit" class="primary">Continue and Enroll Passkey</button></form>`+
		`<div class="actions"><button id="passkey-enroll" type="button" class="primary" hidden>Enroll Passkey</button></div>`+
		`<footer>armari is free software under <a href="%s" target="_blank" rel="noopener noreferrer">AGPL-3.0-or-later (Source code)</a>.</footer>`+
		`</main><script src="/auth/auth.js" defer></script></body></html>`,
		html.EscapeString(next),
		html.EscapeString(tok),
		html.EscapeString(s.sourceURL))
}

// ownerAuthCSS styles the owner login and bootstrap pages with the app's design tokens (values
// copied from src/styles/tokens.css); dark mode follows prefers-color-scheme.
const ownerAuthCSS = `:root{color-scheme:light dark;--bg:#F7F6F2;--surface:#FFFFFF;--ink:#312F2A;--muted:#625F58;--line:#D6D3CB;--accent:#6E1F36;--accent-fg:#FAF7F8;--focus:#6E1F36}
@media (prefers-color-scheme:dark){:root{--bg:#181714;--surface:#252420;--ink:#ECE8E0;--muted:#A8A296;--line:#44413B;--accent:#F2B4C4;--accent-fg:#211015;--focus:#F2B4C4}}
*{box-sizing:border-box}
body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;padding:16px;background:var(--bg);color:var(--ink);font:14px/1.5 system-ui,-apple-system,"Segoe UI","PingFang SC","Hiragino Sans",sans-serif}
.card{width:100%;max-width:420px;padding:24px;border:1px solid var(--line);border-radius:12px;background:var(--surface)}
h1{margin:0 0 12px;font-size:18px;line-height:1.3}
.status{margin:0 0 16px;color:var(--muted)}
.status:empty{display:none}
.actions{display:flex;flex-wrap:wrap;gap:8px;margin:0}
button{min-height:36px;padding:0 16px;border:1px solid var(--line);border-radius:8px;background:var(--surface);color:var(--ink);font:inherit;font-weight:500;cursor:pointer}
button.primary{border-color:var(--accent);background:var(--accent);color:var(--accent-fg)}
button:disabled{opacity:.5;cursor:not-allowed}
button:focus-visible,a:focus-visible{outline:2px solid var(--focus);outline-offset:2px}
[hidden]{display:none!important}
a{color:var(--accent)}
footer{margin-top:24px;font-size:12px;color:var(--muted)}
footer a{color:inherit}
@media (prefers-reduced-motion:no-preference){button{transition:background-color .12s,border-color .12s}}
`

const ownerAuthClientJS = `(function(){
function b64uToBuf(s){var p=s.replace(/-/g,'+').replace(/_/g,'/');while(p.length%4)p+='=';var b=atob(p),a=new Uint8Array(b.length);for(var i=0;i<b.length;i++)a[i]=b.charCodeAt(i);return a.buffer;}
function bufToB64u(buf){var a=new Uint8Array(buf),s='';for(var i=0;i<a.length;i++)s+=String.fromCharCode(a[i]);return btoa(s).replace(/\+/g,'-').replace(/\//g,'_').replace(/=+$/,'');}
function setStatus(m){var el=document.getElementById('status');if(el)el.textContent=m;}
var next=document.body.getAttribute('data-next')||'/';
function msg(k,d){return document.body.getAttribute('data-msg-'+k)||d;}
async function passkeyGet(beginPath,finishPath){
  var r1=await fetch(beginPath,{method:'POST',credentials:'same-origin'});
  if(!r1.ok)throw new Error('begin failed ('+r1.status+')');
  var d1=await r1.json(),pk=d1.options.publicKey;
  pk.challenge=b64uToBuf(pk.challenge);
  if(pk.allowCredentials)pk.allowCredentials=pk.allowCredentials.map(function(c){return Object.assign({},c,{id:b64uToBuf(c.id)});});
  var cred=await navigator.credentials.get({publicKey:pk});
  var payload={id:cred.id,rawId:bufToB64u(cred.rawId),type:cred.type,response:{authenticatorData:bufToB64u(cred.response.authenticatorData),clientDataJSON:bufToB64u(cred.response.clientDataJSON),signature:bufToB64u(cred.response.signature),userHandle:cred.response.userHandle?bufToB64u(cred.response.userHandle):null}};
  var r2=await fetch(finishPath+'?ceremonyId='+encodeURIComponent(d1.ceremonyId),{method:'POST',credentials:'same-origin',headers:{'Content-Type':'application/json'},body:JSON.stringify(payload)});
  if(!r2.ok)throw new Error('verify failed ('+r2.status+')');
}
var loginBtn=document.getElementById('passkey-login');
if(loginBtn){
  loginBtn.addEventListener('click',async function(){
    try{
      setStatus('Waiting for passkey...');
      await passkeyGet('/auth/passkey/login/begin','/auth/passkey/login/finish');
      window.location.assign(next);
    }catch(e){setStatus(String(e));}
  });
}
var reauthBtn=document.getElementById('passkey-reauth');
if(reauthBtn){
  reauthBtn.addEventListener('click',async function(){
    try{
      setStatus(msg('wait','Waiting for passkey...'));
      await passkeyGet('/auth/passkey/reauth/begin','/auth/passkey/reauth/finish');
      setStatus(msg('ok','Passkey verified. You can approve now.'));
      var ok=document.getElementById('consent-approve');
      if(ok)ok.disabled=false;
      reauthBtn.hidden=true;
    }catch(e){setStatus(msg('fail',String(e)));}
  });
}
var bootForm=document.getElementById('bootstrap-form'),enrollBtn=document.getElementById('passkey-enroll');
if(bootForm&&enrollBtn){
  bootForm.addEventListener('submit',async function(ev){
    ev.preventDefault();
    try{
      var r=await fetch('/auth/bootstrap',{method:'POST',credentials:'same-origin',headers:{'Content-Type':'application/x-www-form-urlencoded'},body:new URLSearchParams(new FormData(bootForm))});
      if(!r.ok)throw new Error('bootstrap failed ('+r.status+')');
      bootForm.hidden=true;enrollBtn.hidden=false;
      setStatus('Session established. Enroll a passkey now or continue.');
    }catch(e){setStatus(String(e));}
  });
  enrollBtn.addEventListener('click',async function(){
    try{
      var r1=await fetch('/auth/passkey/register/begin',{method:'POST',credentials:'same-origin'});
      if(!r1.ok)throw new Error('register begin failed ('+r1.status+')');
      var d1=await r1.json(),pk=d1.options.publicKey;
      pk.challenge=b64uToBuf(pk.challenge);
      pk.user.id=b64uToBuf(pk.user.id);
      if(pk.excludeCredentials)pk.excludeCredentials=pk.excludeCredentials.map(function(c){return Object.assign({},c,{id:b64uToBuf(c.id)});});
      var cred=await navigator.credentials.create({publicKey:pk});
      var payload={id:cred.id,rawId:bufToB64u(cred.rawId),type:cred.type,response:{attestationObject:bufToB64u(cred.response.attestationObject),clientDataJSON:bufToB64u(cred.response.clientDataJSON)}};
      var r2=await fetch('/auth/passkey/register/finish?ceremonyId='+encodeURIComponent(d1.ceremonyId),{method:'POST',credentials:'same-origin',headers:{'Content-Type':'application/json'},body:JSON.stringify(payload)});
      if(!r2.ok)throw new Error('register finish failed ('+r2.status+')');
      window.location.assign(next);
    }catch(e){setStatus(String(e));}
  });
}
})();
`

func (s *OwnerAuthService) handleBootstrapRedeem(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	if err := s.CheckCSRF(r, false); err != nil {
		writeAuthError(w, err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		writeAuthError(w, errs.Wrap(errs.CodeInvalidArgument, "invalid form body", err))
		return
	}
	token := r.PostFormValue("token")
	sess, err := s.RedeemBootstrapToken(r.Context(), w, r, token)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	writeAuthJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"sessionId":     sess.ID,
		"expiresAt":     sess.ExpiresAt,
	})
}

func (s *OwnerAuthService) handleSessionStatus(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	if err := s.CheckCSRF(r, true); err != nil {
		writeAuthError(w, err)
		return
	}
	sess, _, err := s.AuthenticateSession(r)
	if err != nil {
		writeAuthJSON(w, http.StatusOK, map[string]any{"authenticated": false})
		return
	}
	pks, _ := s.device.ListPasskeys(r.Context(), false)
	writeAuthJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"sessionId":     sess.ID,
		"expiresAt":     sess.ExpiresAt,
		"passkeyCount":  len(pks),
	})
}

func (s *OwnerAuthService) handleLogout(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	if err := s.CheckCSRF(r, false); err != nil {
		writeAuthError(w, err)
		return
	}
	if err := s.Logout(r.Context(), w, r); err != nil {
		writeAuthError(w, errs.Wrap(errs.CodeInternal, "logout could not revoke the session", err))
		return
	}
	writeAuthJSON(w, http.StatusOK, map[string]any{"loggedOut": true})
}

func (s *OwnerAuthService) handleRegisterBegin(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	if err := s.CheckCSRF(r, false); err != nil {
		writeAuthError(w, err)
		return
	}
	sess, _, err := s.AuthenticateSession(r)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	creation, ceremonyID, err := s.BeginRegistration(r.Context(), sess.ID)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	writeAuthJSON(w, http.StatusOK, map[string]any{
		"ceremonyId": ceremonyID,
		"options":    creation,
	})
}

func (s *OwnerAuthService) handleRegisterFinish(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	if err := s.CheckCSRF(r, false); err != nil {
		writeAuthError(w, err)
		return
	}
	sess, _, err := s.AuthenticateSession(r)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	ceremonyID := strings.TrimSpace(r.URL.Query().Get("ceremonyId"))
	label := strings.TrimSpace(r.URL.Query().Get("label"))
	parsed, err := protocol.ParseCredentialCreationResponseBody(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		writeAuthError(w, errs.Wrap(errs.CodeInvalidArgument, "parse passkey registration payload", err))
		return
	}
	rec, err := s.FinishRegistration(r.Context(), sess.ID, ceremonyID, label, parsed)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	writeAuthJSON(w, http.StatusOK, map[string]any{
		"passkey": rec,
	})
}

func (s *OwnerAuthService) handleLoginBegin(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	if err := s.CheckCSRF(r, false); err != nil {
		writeAuthError(w, err)
		return
	}
	if s.rateLimiter != nil {
		if allowed, retryAfter := s.rateLimiter.AllowIPAction("passkey_login_begin", s.ClientIP(r), rate.Limit(1.0/3.0), 10); !allowed {
			writeAuthError(w, errs.New(errs.CodeRateLimited, "too many passkey login attempts").WithDetail("retryAfter", retryAfter))
			return
		}
	}
	assertion, ceremonyID, err := s.BeginLogin(r.Context(), s.ClientIP(r))
	if err != nil {
		writeAuthError(w, err)
		return
	}
	writeAuthJSON(w, http.StatusOK, map[string]any{
		"ceremonyId": ceremonyID,
		"options":    assertion,
	})
}

func (s *OwnerAuthService) handleReauthBegin(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	if err := s.CheckCSRF(r, false); err != nil {
		writeAuthError(w, err)
		return
	}
	sess, _, err := s.AuthenticateSession(r)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	assertion, ceremonyID, err := s.BeginReauth(r.Context(), sess.ID)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	writeAuthJSON(w, http.StatusOK, map[string]any{
		"ceremonyId": ceremonyID,
		"options":    assertion,
	})
}

func (s *OwnerAuthService) handleReauthFinish(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	if err := s.CheckCSRF(r, false); err != nil {
		writeAuthError(w, err)
		return
	}
	sess, _, err := s.AuthenticateSession(r)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	ceremonyID := strings.TrimSpace(r.URL.Query().Get("ceremonyId"))
	parsed, err := protocol.ParseCredentialRequestResponseBody(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		writeAuthError(w, errs.Wrap(errs.CodeInvalidArgument, "parse passkey assertion payload", err))
		return
	}
	if err := s.FinishReauth(r.Context(), r, sess.ID, ceremonyID, parsed); err != nil {
		writeAuthError(w, err)
		return
	}
	writeAuthJSON(w, http.StatusOK, map[string]any{"fresh": true})
}

func (s *OwnerAuthService) handleLoginFinish(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	if err := s.CheckCSRF(r, false); err != nil {
		writeAuthError(w, err)
		return
	}
	ceremonyID := strings.TrimSpace(r.URL.Query().Get("ceremonyId"))
	parsed, err := protocol.ParseCredentialRequestResponseBody(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		writeAuthError(w, errs.Wrap(errs.CodeInvalidArgument, "parse passkey assertion payload", err))
		return
	}
	sess, err := s.FinishLogin(r.Context(), w, r, ceremonyID, parsed)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	writeAuthJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"sessionId":     sess.ID,
		"expiresAt":     sess.ExpiresAt,
	})
}

func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'")
}

func writeAuthJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAuthError(w http.ResponseWriter, err error) {
	e := errs.FromError(err)
	status, _ := errs.HTTPStatus(e)
	if e.Code == errs.CodeRateLimited {
		if secs, ok := e.Details["retryAfter"].(int); ok && secs > 0 {
			w.Header().Set("Retry-After", fmt.Sprintf("%d", secs))
		} else {
			w.Header().Set("Retry-After", "1")
		}
	}
	writeAuthJSON(w, status, map[string]any{"error": e})
}
