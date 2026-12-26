package sim

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"time"

	"github.com/butttons/rig/internal/config"
)

// Sign computes the webhook signature header value according to spec.Format:
//   - "hmac-sha256": <hex>
//   - "stripe":      t=<unix>,v1=<hex(HMAC-SHA256(secret, "<unix>." + payload))>
//   - "meta":        sha256=<hex(HMAC-SHA256(secret, payload))>
func Sign(spec config.SignerSpec, payload []byte, secretOverride string, now time.Time) (headerName string, headerValue string, err error) {
	secret := secretOverride
	if secret == "" && spec.SecretEnv != "" {
		secret = os.Getenv(spec.SecretEnv)
	}
	if secret == "" {
		secret = spec.DefaultSecret
	}
	if secret == "" {
		return "", "", fmt.Errorf("no secret configured for signer header %q", spec.Header)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	switch spec.Format {
	case "hmac-sha256":
		return spec.Header, hmacSHA256Hex(secret, payload), nil
	case "meta":
		return spec.Header, "sha256=" + hmacSHA256Hex(secret, payload), nil
	case "stripe":
		ts := now.Unix()
		signedPayload := append([]byte(fmt.Sprintf("%d.", ts)), payload...)
		sig := hmacSHA256Hex(secret, signedPayload)
		return spec.Header, fmt.Sprintf("t=%d,v1=%s", ts, sig), nil
	default:
		return "", "", fmt.Errorf("unsupported signer format %q", spec.Format)
	}
}

func hmacSHA256Hex(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}
