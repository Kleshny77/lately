package accounts

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

const telegramTestBotToken = "123456789:fixture-token-for-local-verification"

// This fixture was generated separately with Python's hmac and urlencode.
const telegramTestInitData = "signature=signed_candidate_abc-123" +
	"&user=%7B%22id%22%3A4294967347%2C%22first_name%22%3A%22%D0%A2%D0%B5%D1%81%D1%82+%2B+%26+%3D%22%7D" +
	"&query_id=fixture%3D1%2B2&auth_date=1700000000" +
	"&hash=6815e4ab55435a3c391ba8db6cedb7c9f04ae4551ce74d6739edf66cd1e62d6b"

var telegramTestNow = time.Unix(1700000000, 0)

func TestTelegramInitDataVerifiesIndependentFixture(t *testing.T) {
	verifier := newTelegramTestVerifier(t)
	fields := strings.Split(telegramTestInitData, "&")
	sort.Sort(sort.Reverse(sort.StringSlice(fields)))
	for _, raw := range []string{
		telegramTestInitData,
		strings.Join(fields, "&"),
		strings.ReplaceAll(telegramTestInitData, "%2B", "%2b"),
	} {
		if id, err := verifier.Verify(raw, telegramTestNow); id != 4294967347 || err != nil {
			t.Fatalf("got id %d, error %v, want the signed identifier", id, err)
		}
	}

	for name, raw := range map[string]string{
		"signature changed": strings.Replace(telegramTestInitData, "signed_candidate_abc", "changed_candidate", 1),
		"signature removed": strings.Join(strings.Split(telegramTestInitData, "&")[1:], "&"),
		"user changed":      strings.Replace(telegramTestInitData, "4294967347", "4294967350", 1),
		"hash changed":      strings.Replace(telegramTestInitData, "6815e4ab", "7815e4ab", 1),
		"invalid hex":       strings.Replace(telegramTestInitData, "6815", "w815", 1),
		"hash removed":      strings.Split(telegramTestInitData, "&hash=")[0],
	} {
		t.Run(name, func(t *testing.T) {
			assertTelegramUnauthorized(t, verifier, raw, telegramTestNow)
		})
	}

	otherBot, err := NewTelegramInitDataVerifier("987654321:another-fixture-token")
	if err != nil {
		t.Fatal(err)
	}
	assertTelegramUnauthorized(t, otherBot, telegramTestInitData, telegramTestNow)
}

func TestTelegramInitDataRejectsAmbiguousParametersAndAllowsSignedExtensions(t *testing.T) {
	verifier := newTelegramTestVerifier(t)
	signedExtension := signedTelegramTestInitData(map[string]string{
		"extra":   "information; retained",
		"extra-2": "text with &= and +",
		"extra1":  "",
	})
	if id, err := verifier.Verify(signedExtension, telegramTestNow); id != 42 || err != nil {
		t.Fatalf("got id %d, error %v, want signed data with additional fields", id, err)
	}
	assertTelegramUnauthorized(t, verifier, strings.Replace(signedExtension, "text+with", "changed+with", 1), telegramTestNow)

	hash := strings.Split(telegramTestInitData, "hash=")[1]
	for name, raw := range map[string]string{
		"bad key percent":            telegramTestInitData + "&%GG=x",
		"bad value percent":          telegramTestInitData + "&extra=%",
		"empty parameter":            telegramTestInitData + "&",
		"bare parameter":             telegramTestInitData + "&extra",
		"unescaped semicolon":        telegramTestInitData + "&extra=x;y",
		"duplicate decoded hash":     telegramTestInitData + "&%68ash=" + hash,
		"duplicate decoded user":     telegramTestInitData + "&%75" + strings.Split(telegramTestInitData, "&")[1][1:],
		"duplicate extension":        signedExtension + "&%65xtra=information%3B+retained",
		"empty key":                  signedTelegramTestInitData(map[string]string{"": "value"}),
		"key with whitespace":        signedTelegramTestInitData(map[string]string{"extra field": "value"}),
		"key with equals":            signedTelegramTestInitData(map[string]string{"extra=field": "value"}),
		"key with line break":        signedTelegramTestInitData(map[string]string{"extra\nfield": "value"}),
		"value with line feed":       signedTelegramTestInitData(map[string]string{"extra": "line\nvalue"}),
		"value with carriage return": signedTelegramTestInitData(map[string]string{"extra": "line\rvalue"}),
		"value with null":            signedTelegramTestInitData(map[string]string{"extra": "line\x00value"}),
		"value with invalid UTF-8":   signedTelegramTestInitData(map[string]string{"extra": "\xff"}),
	} {
		t.Run(name, func(t *testing.T) {
			assertTelegramUnauthorized(t, verifier, raw, telegramTestNow)
		})
	}
}

func TestTelegramInitDataRequiresFreshPositiveUnixTime(t *testing.T) {
	verifier := newTelegramTestVerifier(t)
	for _, test := range []struct {
		name     string
		authDate string
		now      time.Time
		allowed  bool
	}{
		{"five minutes old", "1699999700", telegramTestNow, true},
		{"five minutes and one nanosecond", "1699999700", telegramTestNow.Add(time.Nanosecond), false},
		{"expired", "1699999699", telegramTestNow, false},
		{"thirty seconds ahead", "1700000030", telegramTestNow, true},
		{"thirty-one seconds ahead", "1700000031", telegramTestNow, false},
		{"zero", "0", telegramTestNow, false},
		{"negative", "-1700000000", telegramTestNow, false},
		{"fractional", "1700000000.0", telegramTestNow, false},
		{"padded", "01700000000", telegramTestNow, false},
		{"maximum signed integer", "9223372036854775807", telegramTestNow, false},
		{"out of range", "9223372036854775808", telegramTestNow, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := signedTelegramTestInitData(map[string]string{"auth_date": test.authDate})
			if !test.allowed {
				assertTelegramUnauthorized(t, verifier, raw, test.now)
				return
			}
			if id, err := verifier.Verify(raw, test.now); id != 42 || err != nil {
				t.Fatalf("got id %d, error %v, want the signed identifier", id, err)
			}
		})
	}
}

func TestTelegramInitDataRequiresUnambiguousIntegralUserID(t *testing.T) {
	verifier := newTelegramTestVerifier(t)
	for _, id := range []int64{1, 4503599627370495} {
		raw := signedTelegramTestInitData(map[string]string{"user": "{\"id\":" + strconv.FormatInt(id, 10) + "}"})
		if got, err := verifier.Verify(raw, telegramTestNow); got != id || err != nil {
			t.Fatalf("got id %d, error %v, want %d", got, err, id)
		}
	}

	for name, user := range map[string]string{
		"missing user ID":        "{}",
		"wrong field casing":     "{\"ID\":1}",
		"duplicate user ID":      "{\"id\":1,\"\\u0069d\":2}",
		"zero":                   "{\"id\":0}",
		"negative":               "{\"id\":-1}",
		"over 52 bits":           "{\"id\":4503599627370496}",
		"quoted":                 "{\"id\":\"42\"}",
		"fractional":             "{\"id\":42.0}",
		"exponent":               "{\"id\":4e1}",
		"null":                   "{\"id\":null}",
		"non-object":             "[{\"id\":42}]",
		"trailing JSON document": "{\"id\":42} {}",
	} {
		t.Run(name, func(t *testing.T) {
			assertTelegramUnauthorized(t, verifier, signedTelegramTestInitData(map[string]string{"user": user}), telegramTestNow)
		})
	}
}

func TestTelegramInitDataBoundsInputAndRequiresConfiguredVerifier(t *testing.T) {
	verifier := newTelegramTestVerifier(t)
	emptyPadding := signedTelegramTestInitData(map[string]string{"padding": ""})
	padding := strings.Repeat("a", maxTelegramInitDataBytes-len(emptyPadding))
	atLimit := signedTelegramTestInitData(map[string]string{"padding": padding})
	if len(atLimit) != maxTelegramInitDataBytes {
		t.Fatal("fixture did not reach the exact byte limit")
	}
	if id, err := verifier.Verify(atLimit, telegramTestNow); id != 42 || err != nil {
		t.Fatalf("got id %d, error %v, want input at the byte limit to pass", id, err)
	}
	assertTelegramUnauthorized(t, verifier, signedTelegramTestInitData(map[string]string{"padding": padding + "a"}), telegramTestNow)
	assertTelegramUnauthorized(t, verifier, "", telegramTestNow)

	var unconfigured TelegramInitDataVerifier
	assertTelegramUnauthorized(t, &unconfigured, telegramTestInitData, telegramTestNow)
	assertTelegramUnauthorized(t, nil, telegramTestInitData, telegramTestNow)
	if _, err := NewTelegramInitDataVerifier(" \t"); err == nil {
		t.Fatal("missing bot token was accepted")
	}
}

func newTelegramTestVerifier(t *testing.T) *TelegramInitDataVerifier {
	t.Helper()
	verifier, err := NewTelegramInitDataVerifier(telegramTestBotToken)
	if err != nil {
		t.Fatal(err)
	}
	return verifier
}

func assertTelegramUnauthorized(t *testing.T, verifier *TelegramInitDataVerifier, raw string, now time.Time) {
	t.Helper()
	if id, err := verifier.Verify(raw, now); id != 0 || err != ErrUnauthorized {
		t.Fatalf("got id %d, error %v, want only ErrUnauthorized", id, err)
	}
}

func signedTelegramTestInitData(overrides map[string]string) string {
	fields := url.Values{"auth_date": {"1700000000"}, "user": {"{\"id\":42}"}}
	for key, value := range overrides {
		fields.Set(key, value)
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, key := range keys {
		lines = append(lines, key+"="+fields.Get(key))
	}
	keyMAC := hmac.New(sha256.New, []byte("WebAppData"))
	keyMAC.Write([]byte(telegramTestBotToken))
	digest := hmac.New(sha256.New, keyMAC.Sum(nil))
	digest.Write([]byte(strings.Join(lines, "\n")))
	fields.Set("hash", hex.EncodeToString(digest.Sum(nil)))
	return fields.Encode()
}
