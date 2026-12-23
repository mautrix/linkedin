// mautrix-linkedin - A Matrix-LinkedIn puppeting bridge.
// Copyright (C) 2026 Gerardo Rodriguez
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"context"
	"net/url"
	"strings"

	"github.com/rs/zerolog"
	"go.mau.fi/util/l10n"
	"go.mau.fi/util/random"
	"maunium.net/go/mautrix/bridgev2"

	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

const (
	FlowIDGoogle = "google"
	FlowIDApple  = "apple"

	SSOLoginStepID      = "fi.mau.linkedin.login.sso"
	ssoLoginResultField = "fi.mau.linkedin.login.sso_response"

	linkedinGoogleClientID   = "990339570472-k6nqn1tpmitg8pui82bfaun3jrpmiuhs.apps.googleusercontent.com"
	linkedinAppleClientID    = "com.linkedin.LinkedIn.service"
	linkedinAppleRedirectURI = "https://www.linkedin.com/redirect"
)

const googleSSOExtractJS = `new Promise(resolve => {
	const find = () => {
		if (location.hostname !== "accounts.google.com") return;
		const match = document.documentElement.outerHTML.match(/id_token(?:\\u003d|=)(eyJ[A-Za-z0-9_\-]+\.[A-Za-z0-9_\-]+\.[A-Za-z0-9_\-]+)/);
		if (!match) return;
		clearInterval(interval);
		resolve({"` + ssoLoginResultField + `": match[1]});
	};
	const interval = setInterval(find, 500);
	find();
})`

const appleSSOExtractJS = `new Promise(resolve => {
	if (location.hostname !== "appleid.apple.com") return;
	const capture = form => {
		if (!(form instanceof HTMLFormElement)) return false;
		const code = form.elements.namedItem("code")?.value;
		if (code) {
			resolve({"` + ssoLoginResultField + `": code});
			return true;
		}
		const err = form.elements.namedItem("error")?.value;
		if (err) {
			resolve({"` + ssoLoginResultField + `": "error:" + err});
			return true;
		}
		return false;
	};
	if (!window.__mautrixLinkedInAppleSSO) {
		window.__mautrixLinkedInAppleSSO = true;
		for (const name of ["submit", "requestSubmit"]) {
			const original = HTMLFormElement.prototype[name];
			HTMLFormElement.prototype[name] = function(...args) {
				if (window.__mautrixLinkedInAppleCapture?.(this)) return;
				return original.apply(this, args);
			};
		}
		window.addEventListener("submit", evt => {
			if (window.__mautrixLinkedInAppleCapture?.(evt.target)) evt.preventDefault();
		}, true);
	}
	window.__mautrixLinkedInAppleCapture = capture;
})`

func (p *PasswordLogin) ssoStep(errorLine l10n.Message) *bridgev2.LoginStep {
	var loginURL, extractJS string
	instructions, errorInstructions := msgStepSSOGoogleInstructions, msgStepSSOGoogleErrorInstructions
	switch p.ssoProvider {
	case FlowIDGoogle:
		loginURL = "https://accounts.google.com/o/oauth2/v2/auth?" + url.Values{
			"client_id":     {linkedinGoogleClientID},
			"redirect_uri":  {"postmessage"},
			"response_type": {"id_token"},
			"scope":         {"openid email profile"},
			"prompt":        {"select_account"},
			"nonce":         {random.String(16)},
			"origin":        {"https://www.linkedin.com"},
		}.Encode()
		extractJS = googleSSOExtractJS
	case FlowIDApple:
		instructions, errorInstructions = msgStepSSOAppleInstructions, msgStepSSOAppleErrorInstructions
		loginURL = "https://appleid.apple.com/auth/authorize?" + url.Values{
			"client_id":     {linkedinAppleClientID},
			"redirect_uri":  {linkedinAppleRedirectURI},
			"response_type": {"code id_token"},
			"scope":         {"name email"},
			"response_mode": {"form_post"},
		}.Encode()
		extractJS = appleSSOExtractJS
	}
	stepInstructions := instructions.Message()
	if !errorLine.IsZero() {
		stepInstructions = errorInstructions.Render(l10n.Params{"error": errorLine})
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeCookies,
		StepID:       SSOLoginStepID,
		Instructions: stepInstructions,
		CookiesParams: &bridgev2.LoginCookiesParams{
			URL: loginURL,
			Fields: []bridgev2.LoginCookieField{{
				ID:       ssoLoginResultField,
				Required: true,
				Sources: []bridgev2.LoginCookieFieldSource{{
					Type: bridgev2.LoginCookieTypeSpecial,
					Name: ssoLoginResultField,
				}},
			}},
			ExtractJS:  extractJS,
			JSRequired: true,
		},
	}
}

func (p *PasswordLogin) ssoRejectedError() l10n.Message {
	if p.ssoProvider == FlowIDApple {
		return msgErrSSOAppleRejected.Message()
	}
	return msgErrSSOGoogleRejected.Message()
}

func (p *PasswordLogin) submitSSOCookies(ctx context.Context, cookies map[string]string) (*bridgev2.LoginStep, error) {
	token := strings.TrimSpace(cookies[ssoLoginResultField])
	if token == "" {
		return p.ssoStep(msgErrSSOInvalidResult.Message()), nil
	}
	if errCode, isErr := strings.CutPrefix(token, "error:"); isErr {
		if errCode == "user_cancelled_authorize" {
			return p.ssoStep(l10n.Message{}), nil
		}
		return p.ssoStep(p.ssoRejectedError()), nil
	}
	login := p.loginSSO
	if login == nil {
		login = func(ctx context.Context, token string) (*linkedingo.PasswordLoginSession, error) {
			client := p.newLoginClient()
			if p.ssoProvider == FlowIDApple {
				return client.LoginWithApple(ctx, token)
			}
			return client.LoginWithGoogle(ctx, token)
		}
	}
	session, err := login(ctx, token)
	if p.clientHTTP != nil && linkedingo.IsPasswordLoginError(err, linkedingo.PasswordLoginRegionLocked) {
		zerolog.Ctx(ctx).Debug().Msg("LinkedIn redirected the client to its China site, retrying login from the bridge")
		p.clientHTTP = nil
		session, err = login(ctx, token)
	}
	if err != nil {
		return p.handleLoginError(ctx, err)
	}
	return p.complete(ctx, session)
}
