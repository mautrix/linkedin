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
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

const (
	compactActionServerRequest   = 13221
	compactActionConditional     = 13276
	compactActionValidate        = 13340
	compactActionSchedule        = 14044
	compactActionPerExecution    = 14204
	compactActionObserveWorkflow = 14839
)

type flightRow struct {
	id    string
	value any
}

func parseFlightStream(data []byte) ([]flightRow, map[string]string) {
	var rows []flightRow
	textRows := make(map[string]string)
	pos := 0
	for pos < len(data) {
		if data[pos] == '\n' || data[pos] == '\r' {
			pos++
			continue
		}
		lineEnd := bytes.IndexByte(data[pos:], '\n')
		search := data[pos:]
		if lineEnd >= 0 {
			search = data[pos : pos+lineEnd]
		}
		colon := bytes.IndexByte(search, ':')
		if colon < 0 {
			if lineEnd < 0 {
				break
			}
			pos += lineEnd + 1
			continue
		}
		id := string(search[:colon])
		pos += colon + 1
		if pos < len(data) && data[pos] == 'T' {
			if comma := bytes.IndexByte(data[pos+1:], ','); comma > 0 && comma <= 16 {
				if n, err := strconv.ParseUint(string(data[pos+1:pos+1+comma]), 16, 32); err == nil {
					start := pos + 1 + comma + 1
					if int(n) <= len(data)-start {
						textRows[id] = string(data[start : start+int(n)])
						pos = start + int(n)
						if pos < len(data) && data[pos] == '\n' {
							pos++
						}
						continue
					}
				}
			}
		}
		nl := bytes.IndexByte(data[pos:], '\n')
		var line []byte
		if nl < 0 {
			line = data[pos:]
			pos = len(data)
		} else {
			line = data[pos : pos+nl]
			pos += nl + 1
		}
		var value any
		if json.Unmarshal(line, &value) != nil {
			continue
		}
		if s, ok := value.(string); ok {
			textRows[id] = s
		}
		rows = append(rows, flightRow{id: id, value: value})
	}
	return rows, textRows
}

func expandCompactActions(value any, textRows map[string]string, depth int) any {
	if depth > 100 {
		return value
	}
	switch v := value.(type) {
	case map[string]any:
		if raw, ok := v["$c"].(string); ok && len(v) == 1 {
			if decoded := decodeCompactActionRef(raw, textRows); len(decoded) == 1 {
				return decoded[0]
			} else if len(decoded) > 1 {
				return decoded
			}
			return v
		}
		for k, child := range v {
			v[k] = expandCompactActions(child, textRows, depth+1)
		}
		return v
	case []any:
		var out []any
		for i, child := range v {
			if m, ok := child.(map[string]any); ok && len(m) == 1 {
				if raw, ok := m["$c"].(string); ok {
					if decoded := decodeCompactActionRef(raw, textRows); len(decoded) > 0 {
						if out == nil {
							out = make([]any, 0, len(v)+len(decoded))
							out = append(out, v[:i]...)
						}
						out = append(out, decoded...)
						continue
					}
				}
			}
			expanded := expandCompactActions(child, textRows, depth+1)
			if out != nil {
				out = append(out, expanded)
			} else {
				v[i] = expanded
			}
		}
		if out != nil {
			return out
		}
		return v
	}
	return value
}

func decodeCompactActionRef(raw string, textRows map[string]string) []any {
	if strings.HasPrefix(raw, "$") {
		resolved, ok := textRows[raw[1:]]
		if !ok {
			return nil
		}
		raw = resolved
	}
	buf, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil
	}
	return decodeCompactAny(buf, 0)
}

func readProtoVarint(b []byte) (uint64, int, bool) {
	var val uint64
	for i := 0; i < len(b) && i < 10; i++ {
		c := b[i]
		if i == 9 && c > 1 {
			return 0, 0, false
		}
		val |= uint64(c&0x7f) << (7 * i)
		if c&0x80 == 0 {
			return val, i + 1, true
		}
	}
	return 0, 0, false
}

func readProtoField(b []byte) (field int32, wire byte, varint uint64, fixed64 uint64, data []byte, n int, ok bool) {
	tag, tn, tok := readProtoVarint(b)
	if !tok || tag == 0 {
		return 0, 0, 0, 0, nil, 0, false
	}
	field = int32(tag >> 3)
	if field <= 0 {
		return 0, 0, 0, 0, nil, 0, false
	}
	wire = byte(tag & 7)
	pos := tn
	switch wire {
	case 0:
		v, vn, vok := readProtoVarint(b[pos:])
		if !vok {
			return 0, 0, 0, 0, nil, 0, false
		}
		return field, wire, v, 0, nil, pos + vn, true
	case 1:
		if pos+8 > len(b) {
			return 0, 0, 0, 0, nil, 0, false
		}
		return field, wire, 0, binary.LittleEndian.Uint64(b[pos : pos+8]), nil, pos + 8, true
	case 2:
		l, ln, lok := readProtoVarint(b[pos:])
		if !lok || l > uint64(len(b)-pos-ln) {
			return 0, 0, 0, 0, nil, 0, false
		}
		start := pos + ln
		end := start + int(l)
		return field, wire, 0, 0, b[start:end], end, true
	case 5:
		if pos+4 > len(b) {
			return 0, 0, 0, 0, nil, 0, false
		}
		return field, wire, 0, 0, b[pos : pos+4], pos + 4, true
	default:
		return 0, 0, 0, 0, nil, 0, false
	}
}

func decodeCompactAny(b []byte, depth int) []any {
	if depth > 32 {
		return nil
	}
	var typeID int32
	var hasType bool
	var payload []byte
	for pos := 0; pos < len(b); {
		field, wire, v, _, data, n, ok := readProtoField(b[pos:])
		if !ok {
			return nil
		}
		pos += n
		switch {
		case field == 1 && wire == 0:
			typeID = int32((v >> 1) ^ -(v & 1))
			hasType = true
		case field == 2 && wire == 2:
			payload = data
		}
	}
	if !hasType || len(payload) == 0 {
		return nil
	}
	switch typeID {
	case compactActionServerRequest:
		if sr, ok := decodeProtoServerRequest(payload); ok {
			return []any{map[string]any{
				"$type": "proto.sdui.actions.core.ServerRequest",
				"value": sr,
			}}
		}
	case compactActionValidate:
		return decodeCompactValidate(payload, depth+1)
	case compactActionConditional:
		return decodeCompactActionFields(payload, depth+1, 2, 3)
	case compactActionSchedule:
		return decodeCompactActionFields(payload, depth+1, 2)
	case compactActionPerExecution:
		return decodeCompactActionFields(payload, depth+1, 1)
	case compactActionObserveWorkflow:
		return decodeCompactActionFields(payload, depth+1, 3)
	}
	return nil
}

func decodeCompactActionList(b []byte, depth int) []any {
	if depth > 32 {
		return nil
	}
	var out []any
	for pos := 0; pos < len(b); {
		field, wire, _, _, data, n, ok := readProtoField(b[pos:])
		if !ok {
			return nil
		}
		pos += n
		if field == 5 && wire == 2 {
			out = append(out, decodeCompactAny(data, depth+1)...)
		}
	}
	return out
}

func decodeCompactValidate(b []byte, depth int) []any {
	var out []any
	for pos := 0; pos < len(b); {
		field, wire, _, _, data, n, ok := readProtoField(b[pos:])
		if !ok {
			return nil
		}
		pos += n
		if wire != 2 {
			continue
		}
		switch field {
		case 1:
			for vpos := 0; vpos < len(data); {
				vf, vw, _, _, vd, vn, vok := readProtoField(data[vpos:])
				if !vok {
					break
				}
				vpos += vn
				if vw == 2 && (vf == 2 || vf == 3) {
					out = append(out, decodeCompactActionList(vd, depth+1)...)
				}
			}
		case 2, 3:
			out = append(out, decodeCompactActionList(data, depth+1)...)
		}
	}
	return out
}

func decodeCompactActionFields(b []byte, depth int, fields ...int32) []any {
	var out []any
	for pos := 0; pos < len(b); {
		field, wire, _, _, data, n, ok := readProtoField(b[pos:])
		if !ok {
			return nil
		}
		pos += n
		if wire != 2 {
			continue
		}
		for _, want := range fields {
			if field == want {
				out = append(out, decodeCompactActionList(data, depth+1)...)
				break
			}
		}
	}
	return out
}

func decodeProtoServerRequest(b []byte) (map[string]any, bool) {
	var requestID, rumPageKey string
	var requestedArgs map[string]any
	var isStreaming, isApfcEnabled bool
	var maxRetries, backOffMultiplier, maxSeconds int32
	for pos := 0; pos < len(b); {
		field, wire, v, _, data, n, ok := readProtoField(b[pos:])
		if !ok {
			return nil, false
		}
		pos += n
		switch {
		case field == 1 && wire == 2:
			requestID = string(data)
		case field == 6 && wire == 2:
			args, aok := decodeProtoRequestedArguments(data)
			if !aok {
				return nil, false
			}
			requestedArgs = args
		case field == 7 && wire == 0:
			isStreaming = v != 0
		case field == 9 && wire == 2:
			rumPageKey = string(data)
		case field == 10 && wire == 0:
			maxRetries = int32(v)
		case field == 11 && wire == 0:
			backOffMultiplier = int32(v)
		case field == 12 && wire == 0:
			maxSeconds = int32(v)
		case field == 13 && wire == 0:
			isApfcEnabled = v != 0
		}
	}
	if requestID == "" || requestedArgs == nil {
		return nil, false
	}
	return map[string]any{
		"requestId":          requestID,
		"requestedArguments": requestedArgs,
		"isApfcEnabled":      isApfcEnabled,
		"isStreaming":        isStreaming,
		"rumPageKey":         rumPageKey,
		"maxRetries":         maxRetries,
		"backOffMultiplier":  backOffMultiplier,
		"maxSeconds":         maxSeconds,
	}, true
}

func decodeProtoRequestedArguments(b []byte) (map[string]any, bool) {
	var payload map[string]any
	stateKeys := []any{}
	for pos := 0; pos < len(b); {
		field, wire, _, _, data, n, ok := readProtoField(b[pos:])
		if !ok {
			return nil, false
		}
		pos += n
		switch {
		case field == 1 && wire == 2:
			p, pok := decodeProtoStruct(data, 0)
			if !pok {
				return nil, false
			}
			payload = p
		case field == 2 && wire == 2:
			sk, sok := decodeProtoStateKey(data)
			if !sok {
				return nil, false
			}
			stateKeys = append(stateKeys, sk)
		}
	}
	args := map[string]any{
		"$type":              "proto.sdui.actions.requests.RequestedArguments",
		"requestedStateKeys": stateKeys,
		"requestMetadata":    map[string]any{"$type": "proto.sdui.common.RequestMetadata"},
	}
	if payload != nil {
		args["payload"] = payload
	}
	return args, true
}

func decodeProtoStateKey(b []byte) (map[string]any, bool) {
	var value, namespace, keyID string
	var isEncrypted bool
	for pos := 0; pos < len(b); {
		field, wire, v, _, data, n, ok := readProtoField(b[pos:])
		if !ok {
			return nil, false
		}
		pos += n
		switch {
		case field == 1 && wire == 2:
			value = string(data)
		case field == 2 && wire == 2:
			namespace = string(data)
		case field == 3 && wire == 2:
			for kpos := 0; kpos < len(data); {
				kf, kw, _, _, kd, kn, kok := readProtoField(data[kpos:])
				if !kok {
					return nil, false
				}
				kpos += kn
				if kf == 1 && kw == 2 {
					keyID = string(kd)
				}
			}
		case field == 4 && wire == 0:
			isEncrypted = v != 0
		}
	}
	return map[string]any{
		"$type":       "proto.sdui.StateKey",
		"value":       value,
		"namespace":   namespace,
		"isEncrypted": isEncrypted,
		"key": map[string]any{
			"$type": "proto.sdui.Key",
			"value": map[string]any{
				"$case": "id",
				"id":    keyID,
			},
		},
	}, true
}

func decodeProtoStruct(b []byte, depth int) (map[string]any, bool) {
	if depth > 32 {
		return nil, false
	}
	out := make(map[string]any)
	for pos := 0; pos < len(b); {
		field, wire, _, _, data, n, ok := readProtoField(b[pos:])
		if !ok {
			return nil, false
		}
		pos += n
		if field != 1 || wire != 2 {
			continue
		}
		var key string
		var val any
		for epos := 0; epos < len(data); {
			ef, ew, _, _, ed, en, eok := readProtoField(data[epos:])
			if !eok {
				return nil, false
			}
			epos += en
			switch {
			case ef == 1 && ew == 2:
				key = string(ed)
			case ef == 2 && ew == 2:
				v, vok := decodeProtoValue(ed, depth+1)
				if !vok {
					return nil, false
				}
				val = v
			}
		}
		out[key] = val
	}
	return out, true
}

func decodeProtoValue(b []byte, depth int) (any, bool) {
	if depth > 32 {
		return nil, false
	}
	var out any
	for pos := 0; pos < len(b); {
		field, wire, v, f64, data, n, ok := readProtoField(b[pos:])
		if !ok {
			return nil, false
		}
		pos += n
		switch {
		case field == 1 && wire == 0:
			out = nil
		case field == 2 && wire == 1:
			out = math.Float64frombits(f64)
		case field == 3 && wire == 2:
			out = string(data)
		case field == 4 && wire == 0:
			out = v != 0
		case field == 5 && wire == 2:
			s, sok := decodeProtoStruct(data, depth+1)
			if !sok {
				return nil, false
			}
			out = s
		case field == 6 && wire == 2:
			list := []any{}
			for lpos := 0; lpos < len(data); {
				lf, lw, _, _, ld, ln, lok := readProtoField(data[lpos:])
				if !lok {
					return nil, false
				}
				lpos += ln
				if lf == 1 && lw == 2 {
					item, iok := decodeProtoValue(ld, depth+1)
					if !iok {
						return nil, false
					}
					list = append(list, item)
				}
			}
			out = list
		}
	}
	return out, true
}
