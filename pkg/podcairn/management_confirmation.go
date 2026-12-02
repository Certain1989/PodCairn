package podcairn

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// A confirmation is scoped to an authenticated management session and to the
// exact operation and immutable target. It is not a substitute for CSRF or
// revalidating the target in the transaction. No persistent confirmation log.
type confirmationKey struct{}

const confirmationTTL = 10 * time.Minute

func confirmationMAC(r *http.Request, deadline string, fields ...string) string {
	key, _ := r.Context().Value(confirmationKey{}).(string)
	if key == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(key))
	for _, field := range append([]string{"podcairn/management-confirm/v1", deadline}, fields...) {
		mac.Write([]byte(strconv.Itoa(len(field))))
		mac.Write([]byte{':'})
		mac.Write([]byte(field))
	}
	return hex.EncodeToString(mac.Sum(nil))
}
func issueConfirmation(r *http.Request, fields ...string) string {
	deadline := strconv.FormatInt(time.Now().Add(confirmationTTL).Unix(), 10)
	sig := confirmationMAC(r, deadline, fields...)
	if sig == "" {
		return ""
	}
	return deadline + "." + sig
}
func validConfirmation(r *http.Request, token string, fields ...string) bool {
	if len(token) > 90 {
		return false
	}
	deadline, sig, ok := strings.Cut(token, ".")
	until, e := strconv.ParseInt(deadline, 10, 64)
	now := time.Now()
	if !ok || e != nil || until <= now.Unix() || until > now.Add(confirmationTTL).Unix() || len(sig) != 64 {
		return false
	}
	expected := confirmationMAC(r, deadline, fields...)
	return expected != "" && hmac.Equal([]byte(sig), []byte(expected))
}
