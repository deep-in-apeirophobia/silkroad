package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var tokenPattern = regexp.MustCompile(`^[0-9a-f]{32}\.[1-9][0-9]{0,18}\.[0-9a-f]{64}$`)

// No bucket lookup until the token authenticates and is still in date.
func verifyToken(token, key string, now time.Time) (string, int64, bool) {
	if len(key) < 32 || !tokenPattern.MatchString(token) {
		return "", 0, false
	}
	payload := token[:len(token)-65]
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(payload))
	sig, _ := hex.DecodeString(token[len(payload)+1:])
	if !hmac.Equal(mac.Sum(nil), sig) {
		return "", 0, false
	}
	id, exp, _ := strings.Cut(payload, ".")
	expires, err := strconv.ParseInt(exp, 10, 64)
	return id, expires, err == nil && now.Unix() < expires
}

func (s *Server) resolveShare(ctx context.Context, token string) *current {
	id, expires, ok := verifyToken(token, s.shareKey, s.now())
	if !ok {
		return nil
	}
	v, _, err := s.shares.get(ctx, id)
	if err != nil || v == nil || !validName(v.Page) || v.ExpiresAt == nil || v.ExpiresAt.Unix() != expires || v.expired(s.now()) {
		return nil
	}
	return v
}
