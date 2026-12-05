package transport

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const joinTokenPrefix = "bhtj_"

var tokenEncoding = base64.RawURLEncoding.Strict()

// JoinToken carries the bearer secret and the information needed to find and
// authenticate a join endpoint. The server, not the token, determines the
// authorized role, expiry, and whether the secret has already been used.
type JoinToken struct {
	Secret    string    `json:"secret"`
	CAFP      string    `json:"ca_fp"`
	Addrs     []string  `json:"addrs"`
	Role      string    `json:"role"`
	ExpiresAt time.Time `json:"exp"`
}

func NewJoinToken(caFP string, addrs []string, role string, ttl time.Duration) (token, secretHash string, err error) {
	if ttl <= 0 {
		return "", "", errors.New("join token lifetime must be positive")
	}
	t := JoinToken{CAFP: caFP, Addrs: addrs, Role: role, ExpiresAt: time.Now().UTC().Add(ttl)}
	if err := t.validate(); err != nil {
		return "", "", err
	}
	var secret [32]byte
	rand.Read(secret[:])
	t.Secret = tokenEncoding.EncodeToString(secret[:])
	data, err := json.Marshal(t)
	if err != nil {
		return "", "", err
	}
	digest := sha256.Sum256(secret[:])
	return joinTokenPrefix + tokenEncoding.EncodeToString(data), hex.EncodeToString(digest[:]), nil
}

func ParseJoinToken(token string) (JoinToken, error) {
	encoded, ok := strings.CutPrefix(token, joinTokenPrefix)
	if !ok || strings.ContainsAny(encoded, "\r\n") {
		return JoinToken{}, errors.New("invalid join token format")
	}
	data, err := tokenEncoding.DecodeString(encoded)
	if err != nil {
		return JoinToken{}, errors.New("invalid join token encoding")
	}
	var t JoinToken
	if err := json.Unmarshal(data, &t); err != nil {
		return JoinToken{}, errors.New("invalid join token payload")
	}
	if err := t.validate(); err != nil {
		return JoinToken{}, err
	}
	if !t.ExpiresAt.After(time.Now()) {
		return JoinToken{}, errors.New("join token has expired")
	}
	if _, err := decodeSecret(t.Secret); err != nil {
		return JoinToken{}, err
	}
	return t, nil
}

// HashJoinSecret hashes the decoded bearer secret, matching NewJoinToken's
// stored hash. A well-formed but altered secret will not match that hash.
func HashJoinSecret(secret string) (string, error) {
	raw, err := decodeSecret(secret)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw[:])
	return hex.EncodeToString(digest[:]), nil
}

func decodeSecret(secret string) ([32]byte, error) {
	var raw [32]byte
	if len(secret) != tokenEncoding.EncodedLen(len(raw)) || strings.ContainsAny(secret, "\r\n") {
		return raw, errors.New("invalid join token secret")
	}
	if _, err := tokenEncoding.Decode(raw[:], []byte(secret)); err != nil {
		return raw, errors.New("invalid join token secret")
	}
	return raw, nil
}

func (t JoinToken) validate() error {
	if _, err := parseFingerprint(t.CAFP); err != nil {
		return err
	}
	if len(t.Addrs) == 0 || !validRole(t.Role) {
		return errors.New("join token requires addresses and a cluster role")
	}
	for _, addr := range t.Addrs {
		if addr == "" {
			return errors.New("join token contains an empty address")
		}
	}
	return nil
}

func parseFingerprint(fp string) ([sha256.Size]byte, error) {
	var digest [sha256.Size]byte
	if len(fp) != hex.EncodedLen(len(digest)) {
		return digest, errors.New("invalid cluster CA fingerprint")
	}
	if _, err := hex.Decode(digest[:], []byte(fp)); err != nil {
		return digest, errors.New("invalid cluster CA fingerprint")
	}
	return digest, nil
}

func validRole(role string) bool {
	return role == "member" || role == "witness"
}
