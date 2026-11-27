package accounts

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxTelegramInitDataBytes       = 16 * 1024
	telegramMaxAgeSeconds          = 5 * 60
	telegramFutureToleranceSeconds = 30
	maxTelegramUserID              = 1<<52 - 1
)

var telegramFieldName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// TelegramInitDataVerifier verifies launch data for a single bot.
type TelegramInitDataVerifier struct {
	key        [sha256.Size]byte
	configured bool
}

func NewTelegramInitDataVerifier(botToken string) (*TelegramInitDataVerifier, error) {
	if strings.TrimSpace(botToken) == "" {
		return nil, errors.New("telegram bot token is required")
	}
	mac := hmac.New(sha256.New, []byte("WebAppData"))
	_, _ = io.WriteString(mac, botToken)
	v := &TelegramInitDataVerifier{configured: true}
	copy(v.key[:], mac.Sum(nil))
	return v, nil
}

// Verify returns only the numeric user identifier from authenticated launch data.
func (v *TelegramInitDataVerifier) Verify(rawInitData string, now time.Time) (int64, error) {
	if v == nil || !v.configured {
		return 0, ErrUnauthorized
	}
	fields, ok := parseTelegramInitData(rawInitData)
	if !ok || !v.authenticates(fields) || !telegramAuthDateFresh(fields["auth_date"], now) {
		return 0, ErrUnauthorized
	}
	id, ok := telegramUserID(fields["user"])
	if !ok {
		return 0, ErrUnauthorized
	}
	return id, nil
}

func parseTelegramInitData(raw string) (map[string]string, bool) {
	if raw == "" || len(raw) > maxTelegramInitDataBytes || strings.ContainsRune(raw, ';') {
		return nil, false
	}
	fields := make(map[string]string)
	for pair := range strings.SplitSeq(raw, "&") {
		rawKey, rawValue, hasValue := strings.Cut(pair, "=")
		if !hasValue {
			return nil, false
		}
		key, err := url.QueryUnescape(rawKey)
		if err != nil || !telegramFieldName.MatchString(key) {
			return nil, false
		}
		if _, duplicate := fields[key]; duplicate {
			return nil, false
		}
		value, err := url.QueryUnescape(rawValue)
		if err != nil || !utf8.ValidString(value) || strings.ContainsAny(value, "\n\r\x00") {
			return nil, false
		}
		fields[key] = value
	}
	return fields, true
}

func (v *TelegramInitDataVerifier) authenticates(fields map[string]string) bool {
	if len(fields["hash"]) != hex.EncodedLen(sha256.Size) {
		return false
	}
	provided, err := hex.DecodeString(fields["hash"])
	if err != nil {
		return false
	}
	keys := make([]string, 0, len(fields)-1)
	for key := range fields {
		// Bot-side HMAC also covers the signature field used by third-party verifiers.
		if key != "hash" {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, key := range keys {
		lines = append(lines, key+"="+fields[key])
	}
	mac := hmac.New(sha256.New, v.key[:])
	_, _ = io.WriteString(mac, strings.Join(lines, "\n"))
	return hmac.Equal(provided, mac.Sum(nil))
}

func telegramAuthDateFresh(raw string, now time.Time) bool {
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || seconds <= 0 || strconv.FormatInt(seconds, 10) != raw {
		return false
	}
	nowSeconds := now.Unix()
	if seconds > nowSeconds {
		return nowSeconds > math.MaxInt64-telegramFutureToleranceSeconds ||
			seconds <= nowSeconds+telegramFutureToleranceSeconds
	}
	age := nowSeconds - seconds
	return age < telegramMaxAgeSeconds || (age == telegramMaxAgeSeconds && now.Nanosecond() == 0)
}

func telegramUserID(raw string) (int64, bool) {
	decoder := json.NewDecoder(strings.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return 0, false
	}
	var id int64
	fields := make(map[string]struct{})
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return 0, false
		}
		if _, duplicate := fields[key]; duplicate {
			return 0, false
		}
		fields[key] = struct{}{}
		if key == "id" {
			if err := decoder.Decode(&id); err != nil {
				return 0, false
			}
		} else {
			var ignored json.RawMessage
			if err := decoder.Decode(&ignored); err != nil {
				return 0, false
			}
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return 0, false
	}
	if _, err := decoder.Token(); err != io.EOF || id <= 0 || id > maxTelegramUserID {
		return 0, false
	}
	return id, true
}
