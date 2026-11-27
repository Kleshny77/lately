package speech

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

const testAPIKey = "test-speech-credential"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type testResponseBody struct {
	read   func([]byte) (int, error)
	closed bool
}

func (b *testResponseBody) Read(p []byte) (int, error) { return b.read(p) }
func (b *testResponseBody) Close() error {
	b.closed = true
	return nil
}

func testWAV() []byte {
	// A 16 kHz mono PCM file with two samples.
	return []byte("RIFF\x28\x00\x00\x00WAVEfmt \x10\x00\x00\x00" +
		"\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00" +
		"data\x04\x00\x00\x00\x00\x00\xf8\x00")
}

func newTestTranscriber(t *testing.T, f roundTripFunc) *Transcriber {
	t.Helper()
	transcriber, err := NewTranscriber(testAPIKey, f)
	if err != nil {
		t.Fatal(err)
	}
	return transcriber
}

func TestTranscribeSendsFixedMultipartAndPreservesText(t *testing.T) {
	wav := testWAV()
	responseBody := &testResponseBody{read: strings.NewReader(`{"text":"  Вчера съел йогурт.\n"}`).Read}
	calls := 0
	transcriber := newTestTranscriber(t, func(request *http.Request) (*http.Response, error) {
		calls++
		defer request.Body.Close()
		if request.Method != http.MethodPost || request.URL.String() != "https://api.openai.com/v1/audio/transcriptions" {
			t.Fatalf("unexpected request %s %s", request.Method, request.URL)
		}
		if request.Header.Get("Authorization") != "Bearer "+testAPIKey || request.Header.Get("Accept") != "application/json" {
			t.Fatal("unexpected request authentication or response media type")
		}
		if deadline, ok := request.Context().Deadline(); !ok || time.Until(deadline) > requestTimeout {
			t.Fatal("request has no bounded deadline")
		}
		if request.GetBody != nil || request.ContentLength <= int64(len(wav)) {
			t.Fatal("expected a sized, non-replayable multipart body")
		}
		reader, err := request.MultipartReader()
		if err != nil {
			t.Fatal(err)
		}
		metadata := make(map[string]string)
		fileCount := 0
		for {
			part, err := reader.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(part)
			if err != nil {
				t.Fatal(err)
			}
			if part.FormName() == "file" {
				fileCount++
				if part.FileName() != "audio.wav" || part.Header.Get("Content-Type") != "audio/wav" || !bytes.Equal(data, wav) {
					t.Fatal("unexpected multipart audio file")
				}
				continue
			}
			if _, exists := metadata[part.FormName()]; exists {
				t.Fatalf("duplicate field %q", part.FormName())
			}
			metadata[part.FormName()] = string(data)
		}
		wantMetadata := map[string]string{"model": "gpt-transcribe", "languages[]": "ru", "response_format": "json"}
		if fileCount != 1 || !reflect.DeepEqual(metadata, wantMetadata) {
			t.Fatalf("unexpected multipart metadata %v or file count %d", metadata, fileCount)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: responseBody}, nil
	})

	got, err := transcriber.Transcribe(context.Background(), wav)
	if err != nil || got != "  Вчера съел йогурт.\n" || calls != 1 || !responseBody.closed {
		t.Fatalf("got text %q, error %v, calls %d, closed %t", got, err, calls, responseBody.closed)
	}
}

func TestTranscribeRejectsInvalidAudioBeforeTransport(t *testing.T) {
	transcriber := newTestTranscriber(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected outbound request")
		return nil, nil
	})
	oversized := make([]byte, maxAudioBytes+1)
	copy(oversized, testWAV())
	notWAV := testWAV()
	copy(notWAV[8:12], "TEST")
	for name, audio := range map[string][]byte{"empty": nil, "wrong WAV header": notWAV, "oversized": oversized} {
		t.Run(name, func(t *testing.T) {
			if got, err := transcriber.Transcribe(context.Background(), audio); got != "" || err != ErrInvalidAudio {
				t.Fatalf("got %q, %v, want invalid audio", got, err)
			}
		})
	}
}

func TestTranscribeMapsHTTPFailureWithoutReadingBodyOrFollowingRedirect(t *testing.T) {
	for _, test := range []struct {
		status int
		want   error
	}{
		{http.StatusBadRequest, ErrUpstream},
		{http.StatusUnauthorized, ErrAccessDenied},
		{http.StatusForbidden, ErrAccessDenied},
		{http.StatusRequestEntityTooLarge, ErrInvalidAudio},
		{http.StatusUnsupportedMediaType, ErrInvalidAudio},
		{http.StatusUnprocessableEntity, ErrUpstream},
		{http.StatusTooManyRequests, ErrRateLimited},
		{http.StatusInternalServerError, ErrUpstream},
		{http.StatusTemporaryRedirect, ErrUpstream},
	} {
		t.Run(http.StatusText(test.status), func(t *testing.T) {
			calls := 0
			body := &testResponseBody{read: func([]byte) (int, error) {
				t.Fatal("unexpected read of provider error body")
				return 0, io.EOF
			}}
			transcriber := newTestTranscriber(t, func(request *http.Request) (*http.Response, error) {
				calls++
				defer request.Body.Close()
				return &http.Response{
					StatusCode: test.status,
					Header:     http.Header{"Location": {"https://redirect.example/"}},
					Body:       body,
				}, nil
			})
			if got, err := transcriber.Transcribe(context.Background(), testWAV()); got != "" || err != test.want || calls != 1 || !body.closed {
				t.Fatalf("got %q, %v, calls %d, closed %t, want %v", got, err, calls, body.closed, test.want)
			}
		})
	}
}

func TestTranscribeHandlesInvalidOrEmptyResponse(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
		want error
	}{
		{"empty text", `{"text":""}`, ErrNoSpeech},
		{"whitespace text", `{"text":"\n\u00a0\t "}`, ErrNoSpeech},
		{"malformed JSON", `{"text":`, ErrUpstream},
		{"missing text", `{}`, ErrUpstream},
		{"null text", `{"text":null}`, ErrUpstream},
		{"invalid UTF-8", "{\"text\":\"\xff\"}", ErrUpstream},
		{"oversized", `{"text":"` + strings.Repeat("a", maxResponseBytes) + `"}`, ErrUpstream},
		{"echoed credential", `{"text":"` + testAPIKey + `"}`, ErrUpstream},
	} {
		t.Run(test.name, func(t *testing.T) {
			transcriber := newTestTranscriber(t, func(request *http.Request) (*http.Response, error) {
				defer request.Body.Close()
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(test.body))}, nil
			})
			if got, err := transcriber.Transcribe(context.Background(), testWAV()); got != "" || err != test.want {
				t.Fatalf("got %q, %v, want %v", got, err, test.want)
			}
		})
	}
}

func TestTranscribeHonorsCallerContextAndHidesTransportErrors(t *testing.T) {
	providerErr := errors.New("raw provider error with " + testAPIKey)
	for _, test := range []struct {
		name         string
		cancelBefore bool
		cancelOnSend bool
		cancelOnRead bool
		want         error
		wantCalls    int
	}{
		{name: "already canceled", cancelBefore: true, want: context.Canceled},
		{name: "canceled during request", cancelOnSend: true, want: context.Canceled, wantCalls: 1},
		{name: "canceled during response read", cancelOnRead: true, want: context.Canceled, wantCalls: 1},
		{name: "transport failed", want: ErrUpstream, wantCalls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.cancelBefore {
				cancel()
			}
			calls := 0
			transcriber := newTestTranscriber(t, func(request *http.Request) (*http.Response, error) {
				calls++
				defer request.Body.Close()
				if test.cancelOnSend {
					cancel()
				}
				if test.cancelOnRead {
					return &http.Response{StatusCode: http.StatusOK, Body: &testResponseBody{read: func([]byte) (int, error) {
						cancel()
						return 0, providerErr
					}}}, nil
				}
				return nil, providerErr
			})
			if got, err := transcriber.Transcribe(ctx, testWAV()); got != "" || err != test.want || calls != test.wantCalls {
				t.Fatalf("got %q, %v, calls %d, want %v in %d calls", got, err, calls, test.want, test.wantCalls)
			}
		})
	}

	t.Run("expired deadline", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		transcriber := newTestTranscriber(t, func(*http.Request) (*http.Response, error) {
			t.Fatal("unexpected outbound request")
			return nil, nil
		})
		if got, err := transcriber.Transcribe(ctx, testWAV()); got != "" || err != context.DeadlineExceeded {
			t.Fatalf("got %q, %v, want caller deadline exceeded", got, err)
		}
	})
}

func TestNewTranscriberRejectsInvalidAPIKey(t *testing.T) {
	for _, key := range []string{"", "two words", "line\nbreak"} {
		if transcriber, err := NewTranscriber(key, nil); transcriber != nil || err != ErrInvalidAPIKey {
			t.Fatalf("got %v, want invalid API key", err)
		}
	}
}
