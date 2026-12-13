package oauth

import (
	"html/template"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"unicode"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"

	"github.com/signalridge/armari/internal/platform/device"
)

// consentStrings is the user-visible text of the consent and redirect pages.
// This package is headless and may not import the mygo-backed locales package,
// so the five supported locales live in this small table.
type consentStrings struct {
	Title, Client, ClientID, ClientHost, Redirect, Resource, Scopes string
	UnverifiedCIMD, UnverifiedDCR, HostMismatch, NativeRedirect     string
	PasskeyRequired, Verify, Approve, Deny, Waiting, Verified       string
	Returning, Continue, Free, ReauthFailed                         string
	WarningTitle, MismatchTitle                                     string
}

var consentI18n = map[string]consentStrings{
	"en": {
		WarningTitle: "Unverified client", MismatchTitle: "Redirects to another site",
		Title: "Authorize remote access", Client: "Client", ClientID: "Client ID", ClientHost: "Client site",
		Redirect: "Returns to", Resource: "Resource", Scopes: "Scopes",
		UnverifiedCIMD:  "Unverified client. The name above is chosen by the application itself, not verified by Armari. Approve only if you just started this from the site shown as \"Client site\".",
		UnverifiedDCR:   "Unverified client. This application registered itself and its name is self-declared.",
		HostMismatch:    "Warning: the authorization code will be sent to a different site than the client's own site. If you did not expect this, press Deny.",
		NativeRedirect:  "The result is returned to an application on this device.",
		PasskeyRequired: "This client is not preregistered. Confirm with your passkey before approving.",
		Verify:          "Verify with passkey", Approve: "Approve", Deny: "Deny",
		Waiting: "Waiting for passkey...", Verified: "Passkey verified. You can approve now.", ReauthFailed: "Passkey check failed. If no passkey is enrolled yet, open a bootstrap link, enroll a passkey, then retry.",
		Returning: "Returning to the application...", Continue: "Continue",
		Free: "armari is free software under AGPL-3.0-or-later (Source code)",
	},
	"zh-Hans": {
		WarningTitle: "未验证的客户端", MismatchTitle: "将跳转到其他站点",
		Title: "授权远程访问", Client: "客户端", ClientID: "客户端 ID", ClientHost: "客户端站点",
		Redirect: "返回到", Resource: "资源", Scopes: "权限范围",
		UnverifiedCIMD:  "未验证的客户端。上面的名称由应用自行填写，Armari 并未验证。只有在你刚刚从“客户端站点”所示的网站发起此请求时才可批准。",
		UnverifiedDCR:   "未验证的客户端。该应用自行注册，名称为自称。",
		HostMismatch:    "警告：授权码将发送到与客户端自身站点不同的网站。如果这不在你的预期之内，请点击拒绝。",
		NativeRedirect:  "结果将返回给本机上的应用。",
		PasskeyRequired: "该客户端不是预先登记的。批准前请先用通行密钥确认。",
		Verify:          "用通行密钥验证", Approve: "批准", Deny: "拒绝",
		Waiting: "等待通行密钥……", Verified: "通行密钥已验证，现在可以批准。", ReauthFailed: "通行密钥验证失败。如果尚未登记通行密钥，请先打开引导链接登记一个，然后重试。",
		Returning: "正在返回应用……", Continue: "继续",
		Free: "armari 是自由软件，采用 AGPL-3.0-or-later（源代码）",
	},
	"zh-Hant": {
		WarningTitle: "未驗證的用戶端", MismatchTitle: "將跳轉到其他網站",
		Title: "授權遠端存取", Client: "用戶端", ClientID: "用戶端 ID", ClientHost: "用戶端網站",
		Redirect: "返回到", Resource: "資源", Scopes: "權限範圍",
		UnverifiedCIMD:  "未驗證的用戶端。上面的名稱由應用程式自行填寫，Armari 並未驗證。只有在你剛剛從「用戶端網站」所示的網站發起此請求時才可核准。",
		UnverifiedDCR:   "未驗證的用戶端。此應用程式自行註冊，名稱為自稱。",
		HostMismatch:    "警告：授權碼將傳送到與用戶端自身網站不同的網站。如果這不在你的預期之內，請按拒絕。",
		NativeRedirect:  "結果將返回給本機上的應用程式。",
		PasskeyRequired: "此用戶端不是預先登記的。核准前請先用通行金鑰確認。",
		Verify:          "用通行金鑰驗證", Approve: "核准", Deny: "拒絕",
		Waiting: "等待通行金鑰……", Verified: "通行金鑰已驗證，現在可以核准。", ReauthFailed: "通行金鑰驗證失敗。如果尚未登記通行金鑰，請先開啟引導連結登記一個，然後重試。",
		Returning: "正在返回應用程式……", Continue: "繼續",
		Free: "armari 是自由軟體，採用 AGPL-3.0-or-later（原始碼）",
	},
	"de": {
		WarningTitle: "Nicht verifizierter Client", MismatchTitle: "Weiterleitung an eine andere Website",
		Title: "Fernzugriff autorisieren", Client: "Client", ClientID: "Client-ID", ClientHost: "Client-Website",
		Redirect: "Rückgabe an", Resource: "Ressource", Scopes: "Berechtigungen",
		UnverifiedCIMD:  "Nicht verifizierter Client. Der Name oben stammt von der Anwendung selbst und wird von Armari nicht geprüft. Genehmigen Sie nur, wenn Sie dies gerade auf der unter „Client-Website“ gezeigten Seite gestartet haben.",
		UnverifiedDCR:   "Nicht verifizierter Client. Die Anwendung hat sich selbst registriert; der Name ist selbst angegeben.",
		HostMismatch:    "Warnung: Der Autorisierungscode wird an eine andere Website gesendet als die des Clients. Wenn Sie das nicht erwartet haben, wählen Sie Ablehnen.",
		NativeRedirect:  "Das Ergebnis geht an eine Anwendung auf diesem Gerät.",
		PasskeyRequired: "Dieser Client ist nicht vorregistriert. Bestätigen Sie vor der Genehmigung mit Ihrem Passkey.",
		Verify:          "Mit Passkey bestätigen", Approve: "Genehmigen", Deny: "Ablehnen",
		Waiting: "Warte auf Passkey ...", Verified: "Passkey bestätigt. Sie können jetzt genehmigen.", ReauthFailed: "Passkey-Prüfung fehlgeschlagen. Ist noch kein Passkey registriert, öffnen Sie einen Bootstrap-Link, registrieren Sie einen und versuchen Sie es erneut.",
		Returning: "Zurück zur Anwendung ...", Continue: "Weiter",
		Free: "armari ist freie Software unter AGPL-3.0-or-later (Quellcode)",
	},
	"ja": {
		WarningTitle: "未確認のクライアント", MismatchTitle: "別のサイトへ戻ります",
		Title: "リモートアクセスを承認", Client: "クライアント", ClientID: "クライアント ID", ClientHost: "クライアントのサイト",
		Redirect: "戻り先", Resource: "リソース", Scopes: "スコープ",
		UnverifiedCIMD:  "未確認のクライアントです。上の名前はアプリ自身が決めたもので、Armari は確認していません。「クライアントのサイト」に表示されたサイトから今この操作を始めた場合だけ承認してください。",
		UnverifiedDCR:   "未確認のクライアントです。このアプリは自分で登録し、名前は自己申告です。",
		HostMismatch:    "警告: 認可コードはクライアント自身のサイトとは別のサイトに送られます。心当たりがない場合は拒否してください。",
		NativeRedirect:  "結果はこのデバイス上のアプリに返されます。",
		PasskeyRequired: "このクライアントは事前登録されていません。承認の前にパスキーで確認してください。",
		Verify:          "パスキーで確認", Approve: "承認", Deny: "拒否",
		Waiting: "パスキーを待っています...", Verified: "パスキーを確認しました。承認できます。", ReauthFailed: "パスキーの確認に失敗しました。未登録の場合は、ブートストラップリンクを開いて登録してから再試行してください。",
		Returning: "アプリに戻っています...", Continue: "続行",
		Free: "armari は AGPL-3.0-or-later のフリーソフトウェアです（ソースコード）",
	},
}

// pickConsentLocale chooses the best supported locale for an Accept-Language header.
func pickConsentLocale(accept string) consentStrings {
	for _, part := range strings.Split(accept, ",") {
		tag := strings.TrimSpace(strings.SplitN(part, ";", 2)[0])
		lower := strings.ToLower(tag)
		switch {
		case lower == "":
			continue
		case strings.HasPrefix(lower, "zh-hant"), lower == "zh-tw", lower == "zh-hk", lower == "zh-mo":
			return consentI18n["zh-Hant"]
		case strings.HasPrefix(lower, "zh"):
			return consentI18n["zh-Hans"]
		case strings.HasPrefix(lower, "de"):
			return consentI18n["de"]
		case strings.HasPrefix(lower, "ja"):
			return consentI18n["ja"]
		case strings.HasPrefix(lower, "en"):
			return consentI18n["en"]
		}
	}
	return consentI18n["en"]
}

type consentView struct {
	S              consentStrings
	Lang           string
	ClientLabel    string
	ClientID       string
	ClientHost     string // CIMD only: full host, middle-truncated
	ClientDomain   string // CIMD only: registrable domain (eTLD+1), shown bold
	RedirectURI    string
	Warning        string // unverified-client text
	HostMismatch   bool
	NativeRedirect bool
	NeedPasskey    bool // approving must wait for a fresh passkey assertion
	Resource       string
	Scopes         string
	Token          string
	SourceURL      string
}

var consentTmpl = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="{{.Lang}}"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><meta name="color-scheme" content="light dark"><title>{{.S.Title}}</title><link rel="stylesheet" href="/auth/auth.css"></head>
<body data-mode="consent" data-msg-wait="{{.S.Waiting}}" data-msg-ok="{{.S.Verified}}" data-msg-fail="{{.S.ReauthFailed}}">
<main class="card">
<h1>{{.S.Title}}</h1>
<p>{{.S.Client}}: <strong>{{.ClientLabel}}</strong></p>
{{if .Warning}}<fieldset role="alert"><legend><strong>{{.S.WarningTitle}}</strong></legend><p>{{.Warning}}</p></fieldset>{{end}}
{{if .HostMismatch}}<fieldset role="alert"><legend><strong>{{.S.MismatchTitle}}</strong></legend><p>{{.S.HostMismatch}}</p></fieldset>{{end}}
<dl>
{{if .ClientHost}}<dt>{{.S.ClientHost}}</dt><dd><strong>{{.ClientDomain}}</strong><br><code>{{.ClientHost}}</code></dd>{{end}}
<dt>{{.S.ClientID}}</dt><dd><code>{{.ClientID}}</code></dd>
<dt>{{.S.Redirect}}</dt><dd><code>{{.RedirectURI}}</code>{{if .NativeRedirect}}<br>{{.S.NativeRedirect}}{{end}}</dd>
<dt>{{.S.Resource}}</dt><dd><code>{{.Resource}}</code></dd>
<dt>{{.S.Scopes}}</dt><dd><code>{{.Scopes}}</code></dd>
</dl>
{{if .NeedPasskey}}<p id="status" class="status" role="status">{{.S.PasskeyRequired}}</p>
<p class="actions"><button id="passkey-reauth" type="button">{{.S.Verify}}</button></p>{{else}}<p id="status" class="status" role="status"></p>{{end}}
<form method="POST" action="/oauth/authorize">
<input type="hidden" name="consent_token" value="{{.Token}}">
<p class="actions"><button id="consent-approve" class="primary" type="submit" name="decision" value="approve"{{if .NeedPasskey}} disabled{{end}}>{{.S.Approve}}</button>
<button type="submit" name="decision" value="deny">{{.S.Deny}}</button></p>
</form>
<footer><small><a href="{{.SourceURL}}" target="_blank" rel="noopener noreferrer">{{.S.Free}}</a></small></footer>
</main>
{{if .NeedPasskey}}<script src="/auth/auth.js" defer></script>{{end}}
</body></html>
`))

type navigateView struct {
	S      consentStrings
	Lang   string
	Target template.URL
}

var navigateTmpl = template.Must(template.New("nav").Parse(`<!doctype html>
<html lang="{{.Lang}}"><head><meta charset="utf-8"><meta http-equiv="refresh" content="0;url={{.Target}}"><title>{{.S.Returning}}</title></head>
<body><p>{{.S.Returning}} <a href="{{.Target}}" rel="noreferrer">{{.S.Continue}}</a></p></body></html>
`))

func consentLang(s consentStrings) string {
	for k, v := range consentI18n {
		if v.Title == s.Title {
			return k
		}
	}
	return "en"
}

// navigateTo answers a form POST with a 200 page that navigates to target (a
// validated redirect_uri with code/error parameters) instead of a 302. Chromium
// and WebKit apply the consent page's CSP form-action directive to the
// redirect chain of a form submission, which blocks a 302 to the client's
// redirect_uri; a navigation from a normal document is not subject to it.
func navigateTo(w http.ResponseWriter, r *http.Request, target string) {
	s := pickConsentLocale(r.Header.Get("Accept-Language"))
	setNavigateHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	// target was built from a redirect_uri validated at registration, whose
	// schemes exclude javascript:, data: and vbscript:.
	_ = navigateTmpl.Execute(w, navigateView{S: s, Lang: consentLang(s), Target: template.URL(target)})
}

// sanitizeDisplay removes control and bidi/format characters and bounds the
// length of attacker-supplied text shown on the consent page.
func sanitizeDisplay(raw string, maxRunes int) string {
	var b strings.Builder
	n := 0
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if n >= maxRunes {
			b.WriteString("…")
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

// asciiHost renders host with its IDNA (punycode) form appended when it differs,
// so look-alike Unicode hosts are visible as such.
func asciiHost(host string) string {
	host = sanitizeDisplay(host, 253)
	if ascii, err := idna.Lookup.ToASCII(host); err == nil && ascii != host {
		return host + " (" + ascii + ")"
	}
	return host
}

// registrableDomain returns the eTLD+1 of host (the whole host for IP literals
// and unknown suffixes) so the part that identifies the operator is shown first.
func registrableDomain(host string) string {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if _, err := netip.ParseAddr(host); err == nil {
		return host
	}
	if d, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil {
		return d
	}
	return host
}

// truncateMiddle shortens s to at most max runes by eliding the middle, so a
// padded look-alike hostname cannot push its real ending out of view.
func truncateMiddle(s string, max int) string {
	r := []rune(s)
	if len(r) <= max || max < 8 {
		return s
	}
	keep := (max - 1) / 2
	return string(r[:keep]) + "…" + string(r[len(r)-(max-1-keep):])
}

// buildConsentView assembles the consent page model for client and redirectURI.
func buildConsentView(s consentStrings, client device.OAuthClientRecord, redirectURI string) consentView {
	v := consentView{
		S:           s,
		Lang:        consentLang(s),
		ClientID:    sanitizeDisplay(client.ClientID, 300),
		RedirectURI: sanitizeDisplay(redirectURI, 400),
	}
	v.ClientLabel = sanitizeDisplay(client.Name, 80)
	if v.ClientLabel == "" {
		v.ClientLabel = v.ClientID
	}
	ru, err := url.Parse(redirectURI)
	redirectHost := ""
	if err == nil {
		redirectHost = strings.ToLower(ru.Hostname())
	}
	nativeRedirect := err != nil || !strings.EqualFold(ru.Scheme, "https")
	switch client.Kind {
	case device.OAuthClientCIMD:
		v.Warning = s.UnverifiedCIMD
		if cu, cerr := url.Parse(client.ClientID); cerr == nil {
			v.ClientHost = truncateMiddle(asciiHost(cu.Hostname()), 48)
			v.ClientDomain = registrableDomain(cu.Hostname())
			if !nativeRedirect && !strings.EqualFold(registrableDomain(cu.Hostname()), registrableDomain(redirectHost)) {
				v.HostMismatch = true
			}
		}
	case device.OAuthClientDCR:
		v.Warning = s.UnverifiedDCR
	}
	v.NativeRedirect = nativeRedirect
	return v
}

// needsFreshPasskey reports whether approving client requires a fresh passkey
// assertion: anything that is not a preregistered client (H2).
func needsFreshPasskey(kind device.OAuthClientKind) bool {
	return kind != device.OAuthClientPreregistered
}
