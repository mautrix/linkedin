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

package linkedingo

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"golang.org/x/net/html"
)

const (
	passwordAuthenticationRequest = "com.linkedin.sdui.requests.login.authenticate"
	passwordChallengeRouteRequest = "com.linkedin.sdui.requests.challenges.routeToChallengeRequest"
	appChallengeStatusRequest     = "com.linkedin.sdui.requests.challenges.fetchChallengeStatus"
	appChallengeVerifyRequest     = "com.linkedin.sdui.requests.challenges.verifyChallengeRequest"
	appChallengeShownRequest      = "com.linkedin.sdui.requests.trustintervention.recordChallengeShownAuditLog"
	appChallengeScreen            = "com.linkedin.sdui.flagshipnav.trustinterventions.AppChallengeTriggerScreen"
	passwordEncryptionSchemeV1    = "EncryptionScheme_AES_GCM_RSA_2048_OAEP_SHA256_v1"
	passwordEncryptionSchemeV2    = "EncryptionScheme_AES_GCM_RSA_2048_OAEP_SHA256_v2"
)

func serverRequestPath(requestID string) string {
	return "/flagship-web/rsc-action/actions/server-request?sduiid=" + requestID
}

type loginBinding struct {
	Key       string `json:"key"`
	Namespace string `json:"namespace"`
	Encrypted bool
}

type passwordLoginPage struct {
	Action              map[string]any
	Arguments           map[string]any
	Payload             map[string]any
	ScreenID            string
	Encryption          *loginEncryption
	PasswordEncryptions map[string]*passwordEncryption
}

// parsePasswordLoginPage reads the server's React hydration data as data.
// There can be several login panels, including Google, passkeys and profile-based login.
func parsePasswordLoginPage(body []byte) (*passwordLoginPage, error) {
	return parseLoginPage(body, "AuthenticationType_PASSWORD", "identifier", "password")
}

func parseLoginPage(body []byte, authType string, requiredFields ...string) (*passwordLoginPage, error) {
	var page *passwordLoginPage
	var encryption *loginEncryption
	passwordEncryptions := map[string]*passwordEncryption{}
	err := visitLoginHydration(body, func(_ string, value any) {
		if page == nil {
			page = findAuthAction(value, authType, requiredFields, 0)
		}
		if encryption == nil {
			encryption = findLoginEncryption(value, 0)
		}
		findPasswordEncryptions(value, passwordEncryptions, 0)
	})
	if err != nil {
		return nil, err
	}
	if page == nil {
		return nil, fmt.Errorf("%s authentication action was not found", authType)
	}
	page.Encryption = encryption
	page.PasswordEncryptions = passwordEncryptions
	return page, nil
}

func visitLoginHydration(body []byte, visit func(id string, value any)) error {
	tokenizer := html.NewTokenizer(bytes.NewReader(body))
	for {
		switch tokenizer.Next() {
		case html.ErrorToken:
			return errors.New("login bootstrap was not found")
		case html.StartTagToken:
			token := tokenizer.Token()
			if token.Data != "script" {
				continue
			}
			isHydration := false
			for _, attr := range token.Attr {
				isHydration = isHydration || (attr.Key == "id" && attr.Val == "rehydrate-data")
			}
			if !isHydration || tokenizer.Next() != html.TextToken {
				continue
			}
			text := strings.TrimSpace(string(tokenizer.Text()))
			const assignment = "window.__como_rehydration__"
			if !strings.HasPrefix(text, assignment) {
				continue
			}
			text = strings.TrimSpace(strings.TrimPrefix(text, assignment))
			if !strings.HasPrefix(text, "=") {
				continue
			}
			var chunks []string
			decoder := json.NewDecoder(strings.NewReader(strings.TrimSpace(text[1:])))
			if decoder.Decode(&chunks) != nil {
				var ok bool
				chunks, ok = parseJSStringArray(strings.TrimSpace(text[1:]))
				if !ok {
					return errors.New("unsupported login bootstrap")
				}
			}
			visitFlightRows([]byte(strings.Join(chunks, "")), visit)
			return nil
		}
	}
}

func visitFlightRows(data []byte, visit func(id string, value any)) {
	rows, textRows := parseFlightStream(data)
	for _, row := range rows {
		visit(row.id, expandCompactActions(row.value, textRows, 0))
	}
}

func object(value any) map[string]any {
	obj, _ := value.(map[string]any)
	return obj
}

// After verification, LinkedIn redirects to a login screen with an
// automatic onAppear ServerRequest that exchanges the checkpoint proof.
func parseCheckpointCompletion(body []byte) *passwordLoginPage {
	var page *passwordLoginPage
	_ = visitLoginHydration(body, func(_ string, value any) {
		if page == nil {
			page = findCheckpointCompletion(value, 0)
		}
	})
	return page
}

func findCheckpointCompletion(value any, depth int) *passwordLoginPage {
	if depth > 100 {
		return nil
	}
	switch value := value.(type) {
	case map[string]any:
		screen, _ := value["screenId"].(string)
		if strings.HasPrefix(screen, "com.linkedin.sdui.") {
			actions, _ := object(value["onAppear"])["actions"].([]any)
			for _, item := range actions {
				wrapper := object(item)
				action := object(wrapper["value"])
				args := object(action["requestedArguments"])
				payload := object(args["payload"])
				states, hasStates := args["requestedStateKeys"].([]any)
				validProof := func(key string) bool { return validLoginProof(payload, key) }
				if wrapper["$type"] == "proto.sdui.actions.core.ServerRequest" && action["requestId"] == passwordAuthenticationRequest &&
					payload["authenticationType"] == "AuthenticationType_UNKNOWN" && hasStates && len(states) == 0 &&
					validProof("chpToken") && (validProof("vcd") || (validProof("challengeId") && validProof("encryptedRecognizedDeviceFlag"))) {
					return &passwordLoginPage{Action: action, Arguments: args, Payload: payload, ScreenID: screen}
				}
			}
		}
		for _, child := range value {
			if page := findCheckpointCompletion(child, depth+1); page != nil {
				return page
			}
		}
	case []any:
		for _, child := range value {
			if page := findCheckpointCompletion(child, depth+1); page != nil {
				return page
			}
		}
	}
	return nil
}

func validLoginProof(payload map[string]any, key string) bool {
	value, _ := payload[key].(string)
	return value != "" && len(value) <= 8192 && !strings.HasPrefix(value, "$")
}

// findServerRequest returns the first ServerRequest action value with the given request ID.
func findServerRequest(value any, requestID string, depth int) map[string]any {
	if depth > 100 {
		return nil
	}
	switch value := value.(type) {
	case map[string]any:
		if value["requestId"] == requestID && object(value["requestedArguments"]) != nil {
			return value
		}
		for _, child := range value {
			if action := findServerRequest(child, requestID, depth+1); action != nil {
				return action
			}
		}
	case []any:
		for _, child := range value {
			if action := findServerRequest(child, requestID, depth+1); action != nil {
				return action
			}
		}
	}
	return nil
}

func isAllowedAppCompletionStates(payload map[string]any, states []any) bool {
	if len(states) == 0 {
		return true
	}
	if len(states) != 1 {
		return false
	}
	stateKey := object(object(object(states[0])["key"])["value"])
	id, _ := stateKey["id"].(string)
	if stateKey["$case"] != "id" || id == "" {
		return false
	}
	for _, field := range []string{"googleIdToken", "appleAuthorizationCode"} {
		b := object(payload[field])
		if b["key"] == id && b["namespace"] == "MemoryNamespace" {
			return true
		}
	}
	return false
}

// The password response carries the follow-up authenticate request that LinkedIn's
// web client sends once the challenge workflow it started reports success.
func findAppChallengeCompletion(value any, depth int) map[string]any {
	if depth > 100 {
		return nil
	}
	switch value := value.(type) {
	case map[string]any:
		args := object(value["requestedArguments"])
		payload := object(args["payload"])
		states, hasStates := args["requestedStateKeys"].([]any)
		if value["requestId"] == passwordAuthenticationRequest && payload["authenticationType"] == "AuthenticationType_UNKNOWN" &&
			hasStates && isAllowedAppCompletionStates(payload, states) && validLoginProof(payload, "chpToken") && validLoginProof(payload, "challengeId") {
			return value
		}
		for _, child := range value {
			if action := findAppChallengeCompletion(child, depth+1); action != nil {
				return action
			}
		}
	case []any:
		for _, child := range value {
			if action := findAppChallengeCompletion(child, depth+1); action != nil {
				return action
			}
		}
	}
	return nil
}

func findAppChallengeScreen(actions []any) map[string]any {
	for _, item := range actions {
		wrapper := object(item)
		screen := object(object(object(wrapper["value"])["content"])["screen"])
		flowData := object(object(object(screen["requestedArguments"])["payload"])["flowData"])
		if wrapper["$type"] == "proto.sdui.actions.core.Navigate" && screen["screenId"] == appChallengeScreen && isInlineText(flowData["challengeId"]) {
			return screen
		}
	}
	return nil
}

func findAuthAction(value any, authType string, requiredFields []string, depth int) *passwordLoginPage {
	if depth > 100 {
		return nil
	}
	switch value := value.(type) {
	case map[string]any:
		args := object(value["requestedArguments"])
		payload := object(args["payload"])
		if value["requestId"] == passwordAuthenticationRequest && payload["authenticationType"] == authType &&
			(authType != "AuthenticationType_PASSWORD" || payload["isLoginWithProfile"] == false) {
			page := &passwordLoginPage{
				Action:    value,
				Arguments: args,
				Payload:   payload,
				ScreenID:  "com.linkedin.sdui.flagshipnav.login.Login",
			}
			valid := true
			for _, field := range requiredFields {
				if _, err := page.binding(field); err != nil {
					valid = false
					break
				}
			}
			if valid {
				return page
			}
		}
		for _, child := range value {
			if result := findAuthAction(child, authType, requiredFields, depth+1); result != nil {
				return result
			}
		}
	case []any:
		for _, child := range value {
			if result := findAuthAction(child, authType, requiredFields, depth+1); result != nil {
				return result
			}
		}
	}
	return nil
}

func (p *passwordLoginPage) binding(name string) (loginBinding, error) {
	value := object(p.Payload[name])
	key, _ := value["key"].(string)
	namespace, _ := value["namespace"].(string)
	if key == "" || len(key) > 128 || namespace != "MemoryNamespace" {
		return loginBinding{}, errors.New("unsupported password login field binding")
	}
	encrypted, _ := value["isEncrypted"].(bool)
	requested, _ := p.Arguments["requestedStateKeys"].([]any)
	for _, item := range requested {
		state := object(item)
		stateKey := object(object(state["key"])["value"])
		if stateKey["$case"] == "id" && stateKey["id"] == key && state["isEncrypted"] == true {
			encrypted = true
		}
	}
	return loginBinding{Key: key, Namespace: namespace, Encrypted: encrypted}, nil
}

type loginFieldValue struct {
	name  string
	value string
}

func (p *passwordLoginPage) request(identifier, password string) ([]byte, error) {
	return p.buildRequest(
		loginFieldValue{"rememberMeOptInCheckboxState", "Checked"},
		loginFieldValue{"apfc", ""},
		loginFieldValue{"identifier", identifier},
		loginFieldValue{"password", password},
	)
}

func (p *passwordLoginPage) googleRequest(idToken string) ([]byte, error) {
	return p.buildRequest(
		loginFieldValue{"apfc", ""},
		loginFieldValue{"googleIdToken", idToken},
		loginFieldValue{"googleSignInType", "btn"},
	)
}

func (p *passwordLoginPage) appleRequest(authCode string) ([]byte, error) {
	return p.buildRequest(
		loginFieldValue{"apfc", ""},
		loginFieldValue{"appleAuthorizationCode", authCode},
	)
}

func (p *passwordLoginPage) buildRequest(fields ...loginFieldValue) ([]byte, error) {
	states := make([]any, 0, len(fields))
	for _, field := range fields {
		binding, err := p.binding(field.name)
		if err != nil {
			return nil, err
		}
		if pe := p.PasswordEncryptions[binding.Key]; pe != nil {
			field.value, err = pe.encrypt(field.value)
			if err != nil {
				return nil, err
			}
		} else if binding.Encrypted {
			field.value, err = p.Encryption.encrypt(field.value)
			if err != nil {
				return nil, err
			}
		}
		state := map[string]any{
			"key":               binding.Key,
			"namespace":         binding.Namespace,
			"value":             field.value,
			"originalProtoCase": "stringValue",
			"protoKey": map[string]any{
				"$type": "proto.sdui.Key",
				"value": map[string]any{
					"$case": "id",
					"id":    binding.Key,
				},
			},
		}
		if field.name == "apfc" {
			state["value"] = ""
			delete(state, "originalProtoCase")
		}
		states = append(states, state)
	}
	return marshalLoginAction(p.Action, states, p.ScreenID)
}

func marshalLoginAction(action map[string]any, states []any, screenID string) ([]byte, error) {
	args := maps.Clone(object(action["requestedArguments"]))
	args["states"] = states
	args["screenId"] = screenID
	args["knownTemplateIds"] = []string{}
	return json.Marshal(map[string]any{
		"requestId":          action["requestId"],
		"serverRequest":      action,
		"states":             states,
		"requestedArguments": args,
	})
}

type passwordLoginResponse struct {
	InlineCredentialError  bool           `json:"-"`
	ChallengeRoute         map[string]any `json:"-"`
	AppChallenge           map[string]any `json:"-"`
	AppChallengeCompletion map[string]any `json:"-"`
	SSOScreenURLs          []string       `json:"-"`
	Response               *struct {
		Errors           []json.RawMessage `json:"errors"`
		IsRetryable      bool              `json:"isRetryable"`
		CompletionAction struct {
			Actions []struct {
				Type  string `json:"$type"`
				Value struct {
					Content struct {
						NewComponent any `json:"newComponent"`
						URL          struct {
							URLValue struct {
								URL string `json:"url"`
							} `json:"urlValue"`
						} `json:"url"`
					} `json:"content"`
				} `json:"value"`
			} `json:"actions"`
		} `json:"completionAction"`
	} `json:"response"`
}

func parseLoginResponse(body []byte, sso bool) (*passwordLoginResponse, error) {
	rows, textRows := parseFlightStream(body)
	for _, row := range rows {
		if row.id != "0" {
			continue
		}
		expanded := expandCompactActions(row.value, textRows, 0)
		data, err := json.Marshal(expanded)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal expanded login response: %w", err)
		}
		var result passwordLoginResponse
		err = json.Unmarshal(data, &result)
		if err != nil {
			return nil, fmt.Errorf("failed to parse login response: %w", err)
		} else if result.Response == nil {
			return nil, fmt.Errorf("login response doesn't have envelope")
		}
		for _, action := range result.Response.CompletionAction.Actions {
			if action.Type == "proto.sdui.actions.core.ReplaceComponent" && hasInlineCredentialError(action.Value.Content.NewComponent, false, 0) {
				result.InlineCredentialError = true
			}
		}
		if sso {
			hasError, screenURLs := parseSSOResponseActions(data)
			if hasError {
				result.InlineCredentialError = true
			}
			result.SSOScreenURLs = screenURLs
		}
		result.ChallengeRoute, result.AppChallenge, result.AppChallengeCompletion = findChallengeActions(data)
		return &result, nil
	}
	return nil, errors.New("login response record was not found")
}

func parseSSOResponseActions(data []byte) (hasError bool, screenURLs []string) {
	var raw struct {
		Response struct {
			CompletionAction struct {
				Actions []any `json:"actions"`
			} `json:"completionAction"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &raw) != nil {
		return false, nil
	}
	for _, item := range raw.Response.CompletionAction.Actions {
		wrapper := object(item)
		value := object(wrapper["value"])
		switch wrapper["$type"] {
		case "proto.sdui.actions.core.ShowToast":
			if object(value["presetToast"])["category"] == "ToastPresetCategory_ERROR" {
				hasError = true
			}
		case "proto.sdui.actions.core.Navigate":
			screen := object(object(value["content"])["screen"])
			screenURL, _ := screen["url"].(string)
			payload := object(object(screen["requestedArguments"])["payload"])
			errorKey, _ := payload["errorKey"].(string)
			if errorKey != "" || strings.Contains(screenURL, "errorKey=") {
				hasError = true
			} else if screenURL != "" {
				screenURLs = append(screenURLs, screenURL)
			}
		}
	}
	return hasError, screenURLs
}

// Certain errors are reported inline in the hydration data, rather than as a top-level error.
func hasInlineCredentialError(value any, feedback bool, depth int) bool {
	if depth > 100 {
		return false
	}
	switch value := value.(type) {
	case map[string]any:
		feedback = feedback || object(value["viewTrackingSpecs"])["viewName"] == "identifier-password-inline-feedback"
		if children, _ := object(value["textProps"])["children"].([]any); feedback && slices.ContainsFunc(children, isInlineText) {
			return true
		}
		for _, child := range value {
			if hasInlineCredentialError(child, feedback, depth+1) {
				return true
			}
		}
	case []any:
		for _, child := range value {
			if hasInlineCredentialError(child, feedback, depth+1) {
				return true
			}
		}
	case string:
		return feedback && value == "Wrong email or password."
	}
	return false
}

func isInlineText(value any) bool {
	text, _ := value.(string)
	return strings.TrimSpace(text) != "" && !strings.HasPrefix(text, "$")
}

func findChallengeActions(data []byte) (route, appScreen, appCompletion map[string]any) {
	var raw struct {
		Response struct {
			CompletionAction struct {
				Actions []any `json:"actions"`
			} `json:"completionAction"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &raw) != nil {
		return nil, nil, nil
	}
	actions := raw.Response.CompletionAction.Actions
	for _, item := range actions {
		wrapper := object(item)
		action := object(wrapper["value"])
		flowData := object(object(object(action["requestedArguments"])["payload"])["flowData"])
		if wrapper["$type"] == "proto.sdui.actions.core.ServerRequest" && action["requestId"] == passwordChallengeRouteRequest && isInlineText(flowData["challengeId"]) {
			route = action
			break
		}
	}
	return route, findAppChallengeScreen(actions), findAppChallengeCompletion(actions, 0)
}

type loginEncryption struct {
	PublicKey string
	Salt      string
	TokenTTL  float64
	Observed  time.Time
}

func findLoginEncryption(value any, depth int) *loginEncryption {
	if depth > 100 {
		return nil
	}
	switch value := value.(type) {
	case map[string]any:
		key, hasKey := value["rsaPublicKey"].(string)
		salt, hasSalt := value["encryptionSalt"].(string)
		if hasKey && hasSalt {
			ttl, _ := value["tokenTtlMs"].(float64)
			return &loginEncryption{PublicKey: key, Salt: salt, TokenTTL: ttl, Observed: time.Now()}
		}
		for _, child := range value {
			if encryption := findLoginEncryption(child, depth+1); encryption != nil {
				return encryption
			}
		}
	case []any:
		for _, child := range value {
			if encryption := findLoginEncryption(child, depth+1); encryption != nil {
				return encryption
			}
		}
	}
	return nil
}

var errUnsupportedLoginEncryption = errors.New("unsupported login field encryption")

type passwordEncryption struct {
	Scheme       string
	PublicKey    string
	Nonce        string
	Timestamp    int64
	HasTimestamp bool
}

func findPasswordEncryptions(value any, out map[string]*passwordEncryption, depth int) {
	if depth > 100 {
		return
	}
	switch value := value.(type) {
	case map[string]any:
		if data := object(value["passwordEncryptionData"]); data != nil {
			stateKey := object(object(object(value["valueStateKey"])["key"])["value"])
			scheme, _ := data["encryptionScheme"].(string)
			if id, _ := stateKey["id"].(string); stateKey["$case"] == "id" && id != "" && scheme != "" && out[id] == nil {
				pubKey, _ := object(object(data["publicKey"])["expression"])["stringValue"].(string)
				nonce, _ := object(object(data["nonce"])["expression"])["stringValue"].(string)
				ts, hasTS := parseFlightInt64(object(object(data["nonceCreationTimestamp"])["expression"])["signedLongValue"])
				out[id] = &passwordEncryption{
					Scheme:       scheme,
					PublicKey:    pubKey,
					Nonce:        nonce,
					Timestamp:    ts,
					HasTimestamp: hasTS,
				}
			}
		}
		for _, child := range value {
			findPasswordEncryptions(child, out, depth+1)
		}
	case []any:
		for _, child := range value {
			findPasswordEncryptions(child, out, depth+1)
		}
	}
}

func parseFlightInt64(value any) (int64, bool) {
	switch v := value.(type) {
	case string:
		n, err := strconv.ParseInt(strings.TrimPrefix(v, "$n"), 10, 64)
		return n, err == nil
	case float64:
		if v < math.MinInt64 || v >= math.Exp2(63) || math.Trunc(v) != v {
			return 0, false
		}
		return int64(v), true
	default:
		return 0, false
	}
}

func decodeEncryptionBase64(raw string, urlSafe bool) ([]byte, error) {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, raw)
	if urlSafe {
		cleaned = strings.NewReplacer("-", "+", "_", "/").Replace(cleaned)
	}
	return base64.RawStdEncoding.DecodeString(strings.TrimRight(cleaned, "="))
}

func parseRSA2048PublicKey(raw string) (*rsa.PublicKey, error) {
	der, err := decodeEncryptionBase64(raw, false)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to decode base64: %w", errUnsupportedLoginEncryption, err)
	}
	parsed, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to parse pkix: %w", errUnsupportedLoginEncryption, err)
	}
	key, ok := parsed.(*rsa.PublicKey)
	if !ok || key.N.BitLen() != 2048 {
		return nil, fmt.Errorf("%w: unexpected bit length", errUnsupportedLoginEncryption)
	}
	return key, nil
}

func (e *passwordEncryption) encrypt(value string) (string, error) {
	if e == nil {
		return "", errUnsupportedLoginEncryption
	}
	var isV1, isV2 bool
	switch e.Scheme {
	case passwordEncryptionSchemeV1:
		isV1 = true
	case passwordEncryptionSchemeV2:
		isV2 = true
		if !e.HasTimestamp {
			return "", fmt.Errorf("%w: missing nonce creation timestamp", errUnsupportedLoginEncryption)
		}
	default:
		return "", fmt.Errorf("%w: unsupported password encryption scheme %q", errUnsupportedLoginEncryption, e.Scheme)
	}
	key, err := parseRSA2048PublicKey(e.PublicKey)
	if err != nil {
		return "", err
	}
	nonce, err := decodeEncryptionBase64(e.Nonce, isV1)
	if err != nil {
		return "", fmt.Errorf("%w: failed to decode nonce: %w", errUnsupportedLoginEncryption, err)
	} else if len(nonce) != 12 {
		return "", fmt.Errorf("%w: unexpected nonce length %d", errUnsupportedLoginEncryption, len(nonce))
	}
	aesKey := make([]byte, 32)
	_, _ = rand.Read(aesKey)
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return "", fmt.Errorf("%w: failed to create aes cipher: %w", errUnsupportedLoginEncryption, err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("%w: failed to create aes-gcm: %w", errUnsupportedLoginEncryption, err)
	}
	var plaintext []byte
	if isV2 {
		plaintext = make([]byte, 8+len(value))
		binary.BigEndian.PutUint64(plaintext[:8], uint64(e.Timestamp))
		copy(plaintext[8:], value)
	} else {
		plaintext = []byte(value)
	}
	rsaCiphertext, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, key, aesKey, nil)
	if err != nil {
		return "", fmt.Errorf("%w: failed to encrypt aes key: %w", errUnsupportedLoginEncryption, err)
	}
	combined := gcm.Seal(rsaCiphertext, nonce, plaintext, nil)
	if isV1 {
		return base64.RawURLEncoding.EncodeToString(combined), nil
	}
	return base64.StdEncoding.EncodeToString(combined), nil
}

func (e *loginEncryption) encrypt(value string) (string, error) {
	if e == nil {
		return "", errUnsupportedLoginEncryption
	}
	key, err := parseRSA2048PublicKey(e.PublicKey)
	if err != nil {
		return "", err
	}
	salt, err := base64.StdEncoding.DecodeString(e.Salt)
	if err != nil {
		return "", fmt.Errorf("%w: failed to decode salt: %w", errUnsupportedLoginEncryption, err)
	} else if len(salt) != 8 {
		return "", fmt.Errorf("%w: unexpected salt length %d", errUnsupportedLoginEncryption, len(salt))
	}
	if e.TokenTTL > 0 && !e.Observed.IsZero() {
		elapsed := time.Since(e.Observed).Milliseconds()
		serverTime := binary.BigEndian.Uint64(salt)
		if serverTime != 0 && elapsed > 0 {
			binary.BigEndian.PutUint64(salt, serverTime+uint64(elapsed))
		}
	}
	plaintext := make([]byte, 8+len(value))
	copy(plaintext, salt)
	copy(plaintext[8:], value)
	ciphertext, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, key, plaintext, nil)
	if err != nil {
		return "", fmt.Errorf("%w: failed to encrypt: %w", errUnsupportedLoginEncryption, err)
	} else if len(ciphertext) != 256 {
		return "", fmt.Errorf("%w: unexpected ciphertext length %d", errUnsupportedLoginEncryption, len(ciphertext))
	}
	token := append([]byte{1, 1}, ciphertext...)
	return base64.RawURLEncoding.EncodeToString(token), nil
}

func parseJSStringArray(src string) ([]string, bool) {
	src = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(src), ";"))
	if len(src) < 2 || src[0] != '[' || src[len(src)-1] != ']' {
		return nil, false
	}
	src = src[1 : len(src)-1]
	var out []string
	for i := 0; ; {
		for i < len(src) && strings.IndexByte(" \t\r\n", src[i]) >= 0 {
			i++
		}
		if i == len(src) {
			return out, true
		}
		quote := src[i]
		if quote != '\'' && quote != '"' {
			return nil, false
		}
		i++
		var sb strings.Builder
		for {
			if i >= len(src) {
				return nil, false
			}
			ch := src[i]
			i++
			if ch == quote {
				break
			} else if ch != '\\' {
				sb.WriteByte(ch)
				continue
			} else if i >= len(src) {
				return nil, false
			}
			esc := src[i]
			i++
			switch esc {
			case 'n':
				sb.WriteByte('\n')
			case 'r':
				sb.WriteByte('\r')
			case 't':
				sb.WriteByte('\t')
			case 'b':
				sb.WriteByte('\b')
			case 'f':
				sb.WriteByte('\f')
			case 'v':
				sb.WriteByte('\v')
			case '0':
				sb.WriteByte(0)
			case 'x', 'u':
				digits := 2
				if esc == 'u' {
					digits = 4
				}
				if i+digits > len(src) {
					return nil, false
				}
				code, err := strconv.ParseUint(src[i:i+digits], 16, 32)
				if err != nil {
					return nil, false
				}
				i += digits
				r := rune(code)
				if esc == 'u' && utf16.IsSurrogate(r) && i+6 <= len(src) && src[i] == '\\' && src[i+1] == 'u' {
					if low, err := strconv.ParseUint(src[i+2:i+6], 16, 32); err == nil {
						if pair := utf16.DecodeRune(r, rune(low)); pair != unicode.ReplacementChar {
							r = pair
							i += 6
						}
					}
				}
				sb.WriteRune(r)
			case '\r':
				if i < len(src) && src[i] == '\n' {
					i++
				}
			case '\n':
			default:
				sb.WriteByte(esc)
			}
		}
		out = append(out, sb.String())
		for i < len(src) && strings.IndexByte(" \t\r\n", src[i]) >= 0 {
			i++
		}
		if i == len(src) {
			return out, true
		} else if src[i] != ',' {
			return nil, false
		}
		i++
	}
}
