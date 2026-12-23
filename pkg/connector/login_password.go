// mautrix-linkedin - A Matrix-LinkedIn puppeting bridge.
// Copyright (C) 2026 Nick Mills-Barrett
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
	"errors"
	"net/http"
	"strings"

	"github.com/rs/zerolog"
	"go.mau.fi/util/l10n"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"

	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

const FlowIDPassword = "password"
const PasswordLoginStepID = "fi.mau.linkedin.login.credentials"
const PasswordLoginFallbackStepID = "fi.mau.linkedin.login.browser_fallback"
const PasswordLoginEmailCodeStepID = "fi.mau.linkedin.login.email_code"
const PasswordLoginSMSCodeStepID = "fi.mau.linkedin.login.sms_code"
const PasswordLoginTOTPCodeStepID = "fi.mau.linkedin.login.totp_code"
const PasswordLoginAppMethodStepID = "fi.mau.linkedin.login.app_method"
const PasswordLoginAppApprovalStepID = "fi.mau.linkedin.login.app_approval"

type passwordCheckpoint interface {
	Kind() linkedingo.PasswordCheckpointKind
	CanTryAnotherWay() bool
	SubmitCode(context.Context, string) (*linkedingo.PasswordLoginSession, error)
	WaitForApp(context.Context) (*linkedingo.PasswordLoginSession, error)
	TryAnotherWay(context.Context) (*linkedingo.PasswordLoginSession, error)
}

type PasswordLogin struct {
	user        *bridgev2.User
	main        *LinkedInConnector
	ssoProvider string
	clientHTTP  http.RoundTripper
	browser     *CookieLogin
	checkpoint  passwordCheckpoint
	login       func(context.Context, string, string) (*linkedingo.PasswordLoginSession, error)
	loginSSO    func(context.Context, string) (*linkedingo.PasswordLoginSession, error)
}

var _ bridgev2.LoginProcessWithParams = (*PasswordLogin)(nil)
var _ bridgev2.LoginProcessUserInput = (*PasswordLogin)(nil)
var _ bridgev2.LoginProcessCookies = (*PasswordLogin)(nil)
var _ bridgev2.LoginProcessDisplayAndWait = (*PasswordLogin)(nil)
var _ bridgev2.LoginProcessStepCancel = (*PasswordLogin)(nil)

func newPasswordLogin(user *bridgev2.User, main *LinkedInConnector) *PasswordLogin {
	return &PasswordLogin{user: user, main: main}
}

func newSSOLogin(user *bridgev2.User, main *LinkedInConnector, provider string) *PasswordLogin {
	return &PasswordLogin{user: user, main: main, ssoProvider: provider}
}

func (p *PasswordLogin) initialStep() *bridgev2.LoginStep {
	if p.ssoProvider != "" {
		return p.ssoStep(l10n.Message{})
	}
	return passwordLoginStep(msgStepCredentialsInstructions.Message())
}

func passwordLoginStep(instructions l10n.Message) *bridgev2.LoginStep {
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       PasswordLoginStepID,
		Instructions: instructions,
		UserInputParams: &bridgev2.LoginUserInputParams{Fields: []bridgev2.LoginInputDataField{
			{Type: bridgev2.LoginInputFieldTypeUsername, ID: "identifier", Name: msgFieldIdentifierName.Message(), AutofillDomain: "linkedin.com"},
			{Type: bridgev2.LoginInputFieldTypePassword, ID: "password", Name: msgFieldPasswordName.Message(), AutofillDomain: "linkedin.com"},
		}},
	}
}

func (p *PasswordLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	return p.StartWithParams(ctx, bridgev2.LoginStartParams{})
}

func (p *PasswordLogin) StartWithParams(ctx context.Context, params bridgev2.LoginStartParams) (*bridgev2.LoginStep, error) {
	if params.HTTP != nil {
		p.clientHTTP = params.HTTP
	}
	zerolog.Ctx(ctx).Debug().Bool("client_http", p.clientHTTP != nil).Str("sso_provider", p.ssoProvider).Msg("Starting LinkedIn native login")
	return p.initialStep(), nil
}

func (p *PasswordLogin) Cancel() {
	// No-op, there are no persistent connections to cancel.
}

func passwordCodeStep(kind linkedingo.PasswordCheckpointKind, instructions l10n.Message) *bridgev2.LoginStep {
	stepID, name, autofillDomain := PasswordLoginEmailCodeStepID, msgFieldEmailCodeName.Message(), ""
	if kind == linkedingo.PasswordCheckpointSMS {
		stepID, name = PasswordLoginSMSCodeStepID, msgFieldSMSCodeName.Message()
	} else if kind == linkedingo.PasswordCheckpointTOTP {
		stepID, name, autofillDomain = PasswordLoginTOTPCodeStepID, msgFieldTOTPCodeName.Message(), "linkedin.com"
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       stepID,
		Instructions: instructions,
		UserInputParams: &bridgev2.LoginUserInputParams{Fields: []bridgev2.LoginInputDataField{{
			Type:           bridgev2.LoginInputFieldType2FACode,
			ID:             "code",
			Name:           name,
			Pattern:        `^[0-9]{6}$`,
			MinLength:      6,
			MaxLength:      6,
			AutofillDomain: autofillDomain,
		}}},
	}
}

func (p *PasswordLogin) SubmitUserInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	if p.checkpoint != nil && p.browser == nil {
		if p.checkpoint.Kind() == linkedingo.PasswordCheckpointApp {
			switch input["action"] {
			case "Approve in LinkedIn app":
				return p.appApprovalStep(), nil
			case "Try another way":
				if p.checkpoint.CanTryAnotherWay() {
					session, err := p.checkpoint.TryAnotherWay(ctx)
					return p.finishCheckpoint(ctx, session, err)
				}
			}
			return p.appMethodStep(), nil
		}
		session, err := p.checkpoint.SubmitCode(ctx, strings.TrimSpace(input["code"]))
		return p.finishCheckpoint(ctx, session, err)
	}
	if p.browser != nil {
		switch input["action"] {
		case "Continue in browser":
			p.checkpoint = nil
			step, err := p.browser.Start(ctx)
			if step != nil {
				step.Instructions = msgStepBrowserInstructions.Message()
			}
			return step, err
		case "Try email and password again", "Try Google sign-in again", "Try Apple sign-in again":
			p.browser = nil
			p.checkpoint = nil
			return p.initialStep(), nil
		default:
			return p.fallbackStep(msgStepFallbackInstructions.Message()), nil
		}
	}
	if p.ssoProvider != "" {
		return p.ssoStep(l10n.Message{}), nil
	}
	identifier, password := strings.TrimSpace(input["identifier"]), input["password"]
	if identifier == "" || password == "" {
		return passwordLoginStep(msgStepCredentialsMissingInstructions.Message()), nil
	}
	login := p.login
	if login == nil {
		login = p.newLoginClient().Login
	}
	session, err := login(ctx, identifier, password)
	if p.clientHTTP != nil && linkedingo.IsPasswordLoginError(err, linkedingo.PasswordLoginRegionLocked) {
		zerolog.Ctx(ctx).Debug().Msg("LinkedIn redirected the client to its China site, retrying login from the bridge")
		p.clientHTTP = nil
		session, err = p.newLoginClient().Login(ctx, identifier, password)
	}
	if err != nil {
		return p.handleLoginError(ctx, err)
	}
	return p.complete(ctx, session)
}

func (p *PasswordLogin) appMethodStep() *bridgev2.LoginStep {
	options := []bridgev2.LoginInputOption{{Value: "Approve in LinkedIn app", Label: msgOptionApproveInApp.Message()}}
	if p.checkpoint.CanTryAnotherWay() {
		options = append(options, bridgev2.LoginInputOption{Value: "Try another way", Label: msgOptionTryAnotherWay.Message()})
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       PasswordLoginAppMethodStepID,
		Instructions: msgStepAppMethodInstructions.Message(),
		UserInputParams: &bridgev2.LoginUserInputParams{Fields: []bridgev2.LoginInputDataField{{
			Type:    bridgev2.LoginInputFieldTypeSelect,
			ID:      "action",
			Name:    msgFieldVerificationMethodName.Message(),
			Options: options,
		}}},
	}
}

func (p *PasswordLogin) appApprovalStep() *bridgev2.LoginStep {
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeDisplayAndWait,
		StepID:       PasswordLoginAppApprovalStepID,
		Instructions: msgStepAppApprovalInstructions.Message(),
		DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{
			Type:      bridgev2.LoginDisplayTypeNothing,
			CanCancel: true,
		},
	}
}

func (p *PasswordLogin) Wait(ctx context.Context) (*bridgev2.LoginStep, error) {
	if p.checkpoint == nil || p.browser != nil || p.checkpoint.Kind() != linkedingo.PasswordCheckpointApp {
		return nil, ErrLoginUnknown.WithLoginErrorKind(mautrix.LoginErrorKindInternal)
	}
	session, err := p.checkpoint.WaitForApp(ctx)
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	if errors.Is(err, bridgev2.ErrLoginStepCancelled) {
		return nil, err
	}
	return p.finishCheckpoint(ctx, session, err)
}

func (p *PasswordLogin) CancelStep(ctx context.Context) (*bridgev2.LoginStep, error) {
	if p.checkpoint == nil || p.browser != nil || p.checkpoint.Kind() != linkedingo.PasswordCheckpointApp {
		return nil, ErrLoginUnknown.WithLoginErrorKind(mautrix.LoginErrorKindInternal)
	}
	return p.appMethodStep(), nil
}

func (p *PasswordLogin) finishCheckpoint(ctx context.Context, session *linkedingo.PasswordLoginSession, err error) (*bridgev2.LoginStep, error) {
	if err != nil {
		return p.handleLoginError(ctx, err)
	}
	p.checkpoint = nil
	return p.complete(ctx, session)
}

func (p *PasswordLogin) newLoginClient() *linkedingo.PasswordLoginClient {
	httpClient := &http.Client{Transport: p.clientHTTP}
	if p.clientHTTP == nil {
		httpClient = p.main.Bridge.GetHTTPClientSettings().Compile()
	}
	client := linkedingo.NewPasswordLoginClient(httpClient)
	client.LogRedactedLoginResponses = p.main.Config.LogRedactedLoginResponses
	return client
}

func (p *PasswordLogin) handleLoginError(ctx context.Context, err error) (*bridgev2.LoginStep, error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	var loginErr *linkedingo.PasswordLoginError
	if !errors.As(err, &loginErr) {
		return nil, ErrLoginUnavailable
	}
	zerolog.Ctx(ctx).Warn().Str("kind", string(loginErr.Kind)).Str("stage", loginErr.Stage).
		Int("status", loginErr.Status).Msg("LinkedIn native login did not complete")
	switch loginErr.Kind {
	case linkedingo.PasswordLoginRateLimited:
		return nil, ErrLoginRateLimited
	case linkedingo.PasswordLoginUnavailable:
		return nil, ErrLoginUnavailable
	case linkedingo.PasswordLoginRejected:
		switch loginErr.Stage {
		case "email_code":
			return passwordCodeStep(linkedingo.PasswordCheckpointEmail, msgStepEmailCodeRejectedInstructions.Message()), nil
		case "sms_code":
			return passwordCodeStep(linkedingo.PasswordCheckpointSMS, msgStepSMSCodeRejectedInstructions.Message()), nil
		case "totp_code":
			return passwordCodeStep(linkedingo.PasswordCheckpointTOTP, msgStepTOTPCodeRejectedInstructions.Message()), nil
		case "app_approval_expired":
			return p.fallbackStep(msgStepFallbackAppExpiredInstructions.Message()), nil
		case "authenticate", "input":
			p.checkpoint = nil
			if p.ssoProvider != "" {
				return p.ssoStep(p.ssoRejectedError()), nil
			}
			return passwordLoginStep(msgStepCredentialsRejectedInstructions.Message()), nil
		case "checkpoint_complete":
			return p.fallbackStep(msgStepFallbackVerifiedInstructions.Message()), nil
		default:
			return p.fallbackStep(msgStepFallbackFailedInstructions.Message()), nil
		}
	case linkedingo.PasswordLoginChallenge:
		// Avoid assigning a typed nil to the checkpoint interface.
		p.checkpoint = nil
		if checkpoint := loginErr.Checkpoint(); checkpoint != nil {
			p.checkpoint = checkpoint
			switch checkpoint.Kind() {
			case linkedingo.PasswordCheckpointEmail:
				return passwordCodeStep(checkpoint.Kind(), msgStepEmailCodeInstructions.Message()), nil
			case linkedingo.PasswordCheckpointSMS:
				return passwordCodeStep(checkpoint.Kind(), msgStepSMSCodeInstructions.Message()), nil
			case linkedingo.PasswordCheckpointTOTP:
				return passwordCodeStep(checkpoint.Kind(), msgStepTOTPCodeInstructions.Message()), nil
			case linkedingo.PasswordCheckpointApp:
				return p.appMethodStep(), nil
			}
		}
		return p.fallbackStep(msgStepFallbackChallengeInstructions.Message()), nil
	default:
		return p.fallbackStep(msgStepFallbackFailedInstructions.Message()), nil
	}
}

func (p *PasswordLogin) complete(ctx context.Context, session *linkedingo.PasswordLoginSession) (*bridgev2.LoginStep, error) {
	if session == nil || session.Cookies == nil {
		return nil, ErrLoginUnknown.WithLoginErrorKind(mautrix.LoginErrorKindInternal)
	}
	return p.main.completeLinkedInLogin(ctx, p.user, session.Cookies, "", "", session.BrowserHeaders)
}

func (p *PasswordLogin) fallbackStep(instructions l10n.Message) *bridgev2.LoginStep {
	p.browser = &CookieLogin{user: p.user, main: p.main, allowSSO: p.ssoProvider != ""}
	retryOption := bridgev2.LoginInputOption{Value: "Try email and password again", Label: msgOptionTryPasswordAgain.Message()}
	switch p.ssoProvider {
	case FlowIDGoogle:
		retryOption = bridgev2.LoginInputOption{Value: "Try Google sign-in again", Label: msgOptionTryGoogleAgain.Message()}
	case FlowIDApple:
		retryOption = bridgev2.LoginInputOption{Value: "Try Apple sign-in again", Label: msgOptionTryAppleAgain.Message()}
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       PasswordLoginFallbackStepID,
		Instructions: instructions,
		UserInputParams: &bridgev2.LoginUserInputParams{Fields: []bridgev2.LoginInputDataField{{
			Type: bridgev2.LoginInputFieldTypeSelect,
			ID:   "action",
			Name: msgFieldSignInMethodName.Message(),
			Options: []bridgev2.LoginInputOption{
				{Value: "Continue in browser", Label: msgOptionContinueInBrowser.Message()},
				retryOption,
			},
		}}},
	}
}

func (p *PasswordLogin) SubmitCookies(ctx context.Context, cookies map[string]string) (*bridgev2.LoginStep, error) {
	if p.browser != nil {
		return p.browser.SubmitCookies(ctx, cookies)
	}
	if p.ssoProvider != "" {
		return p.submitSSOCookies(ctx, cookies)
	}
	return nil, ErrLoginUnknown.WithLoginErrorKind(mautrix.LoginErrorKindInternal)
}
