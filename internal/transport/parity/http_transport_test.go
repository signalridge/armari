package parity_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/signalridge/armari/internal/platform/errs"
)

func (h *parityHarness) invokeHTTP(ctx context.Context, opName, inputJSON string) transportOutcome {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.http.URL+"/api/v1/ops/"+opName, strings.NewReader(inputJSON))
	if err != nil {
		h.t.Fatalf("http.NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer parity-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("http.Do: %v", err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errWrap struct {
			Error errs.Error `json:"error"`
		}
		if json.Unmarshal(buf.Bytes(), &errWrap) == nil && errWrap.Error.Code != "" {
			return transportOutcome{
				surface:  "http",
				errCode:  errWrap.Error.Code,
				httpCode: resp.StatusCode,
				httpAuth: resp.Header.Get("WWW-Authenticate"),
			}
		}
		return transportOutcome{
			surface:  "http",
			errCode:  errs.CodeInternal,
			httpCode: resp.StatusCode,
		}
	}
	if metaEnc := strings.TrimSpace(resp.Header.Get("X-Armari-Meta-Json")); metaEnc != "" {
		metaJSON, decErr := base64.StdEncoding.DecodeString(metaEnc)
		if decErr != nil {
			h.t.Fatalf("http %s decode X-Armari-Meta-Json: %v", opName, decErr)
		}
		return transportOutcome{
			surface:    "http",
			ok:         true,
			bodyJSON:   canonicalJSON(h.t, metaJSON),
			binaryMIME: resp.Header.Get("Content-Type"),
			binaryData: append([]byte(nil), buf.Bytes()...),
			httpCode:   resp.StatusCode,
		}
	}
	return transportOutcome{
		surface:  "http",
		ok:       true,
		bodyJSON: canonicalJSON(h.t, buf.Bytes()),
		httpCode: resp.StatusCode,
	}
}
