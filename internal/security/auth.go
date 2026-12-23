package security

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func SafeCompareSecret(provided, expected string) bool {
	if expected == "" {
		return true
	}
	hashA := sha256.Sum256([]byte(provided))
	hashB := sha256.Sum256([]byte(expected))
	return subtle.ConstantTimeCompare(hashA[:], hashB[:]) == 1
}

func ExtractAdminKeyFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	if v := strings.TrimSpace(r.Header.Get("x-admin-key")); v != "" {
		return v
	}
	if auth := r.Header.Get("Authorization"); auth != "" {
		fields := strings.Fields(auth)
		if len(fields) >= 2 && strings.EqualFold(fields[0], "Bearer") {
			rest := strings.TrimSpace(auth[strings.Index(strings.ToLower(auth), "bearer")+len("bearer"):])
			if rest != "" {
				return rest
			}
		}
	}
	if r.URL != nil {
		q := r.URL.Query()
		for _, k := range []string{"admin_key", "x-admin-key", "key"} {
			if v := strings.TrimSpace(q.Get(k)); v != "" {
				return v
			}
		}
	}
	return ""
}

func CreateProxySessionToken(secretKey string, ttl time.Duration) string {
	if ttl <= 0 {
		ttl = 12 * time.Hour
	}
	expiresAt := time.Now().Add(ttl).UnixMilli()
	nonceBytes := make([]byte, 8)
	_, _ = rand.Read(nonceBytes)
	nonce := hex.EncodeToString(nonceBytes)
	payload := fmt.Sprintf("%d.%s", expiresAt, nonce)
	mac := hmac.New(sha256.New, []byte(secretKey))
	_, _ = mac.Write([]byte(payload))
	sig := hex.EncodeToString(mac.Sum(nil))
	return payload + "." + sig
}

func VerifyProxySessionToken(token, secretKey string, now time.Time) bool {
	if token == "" || secretKey == "" {
		return false
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	expiresAtMs, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || expiresAtMs <= now.UnixMilli() {
		return false
	}
	payload := parts[0] + "." + parts[1]
	mac := hmac.New(sha256.New, []byte(secretKey))
	_, _ = mac.Write([]byte(payload))
	expectedSig := hex.EncodeToString(mac.Sum(nil))
	return SafeCompareSecret(parts[2], expectedSig)
}
