package speech

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	transcriptionsURL  = "https://api.openai.com/v1/audio/transcriptions"
	transcriptionModel = "gpt-transcribe"
	requestTimeout     = 45 * time.Second
	maxAudioBytes      = 25_000_000 // The API's 25 MB limit applies to the file.
	maxResponseBytes   = 1 << 20
)

var (
	ErrInvalidAPIKey = errors.New("invalid speech API key")
	ErrInvalidAudio  = errors.New("invalid transcription audio")
	ErrNoSpeech      = errors.New("no speech in transcription")
	ErrAccessDenied  = errors.New("transcription access denied")
	ErrRateLimited   = errors.New("transcription rate limited")
	ErrUpstream      = errors.New("transcription service failed")
)

type Transcriber struct {
	apiKey    string
	transport http.RoundTripper
}

// NewTranscriber uses the default HTTP transport when transport is nil.
func NewTranscriber(apiKey string, transport http.RoundTripper) (*Transcriber, error) {
	if apiKey == "" || strings.ContainsFunc(apiKey, func(r rune) bool { return r < '!' || r > '~' }) {
		return nil, ErrInvalidAPIKey
	}
	if transport == nil {
		transport = http.DefaultTransport
	}
	return &Transcriber{apiKey: apiKey, transport: transport}, nil
}

// Transcribe sends one prepared RIFF/WAVE file and returns the transcription as received.
func (t *Transcriber) Transcribe(ctx context.Context, wav []byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(wav) < 12 || len(wav) > maxAudioBytes || string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		return "", ErrInvalidAudio
	}

	requestCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	request, err := transcriptionRequest(requestCtx, wav)
	if err != nil {
		return "", ErrUpstream
	}
	if err := requestCtx.Err(); err != nil {
		return "", err
	}
	request.Header.Set("Authorization", "Bearer "+t.apiKey)
	request.Header.Set("Accept", "application/json")

	// Use the transport directly so a redirect cannot resend the audio or authorization.
	response, requestErr := t.transport.RoundTrip(request)
	if response != nil && response.Body != nil {
		defer response.Body.Close()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := requestCtx.Err(); err != nil {
		return "", err
	}
	if requestErr != nil || response == nil || response.Body == nil {
		return "", ErrUpstream
	}
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType:
		return "", ErrInvalidAudio
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", ErrAccessDenied
	case http.StatusTooManyRequests:
		return "", ErrRateLimited
	default:
		return "", ErrUpstream
	}

	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := requestCtx.Err(); err != nil {
		return "", err
	}
	if readErr != nil || len(body) > maxResponseBytes || !utf8.Valid(body) {
		return "", ErrUpstream
	}
	var result struct {
		Text *string `json:"text"`
	}
	if json.Unmarshal(body, &result) != nil || result.Text == nil || strings.Contains(*result.Text, t.apiKey) {
		return "", ErrUpstream
	}
	if strings.TrimSpace(*result.Text) == "" {
		return "", ErrNoSpeech
	}
	return *result.Text, nil
}

func transcriptionRequest(ctx context.Context, wav []byte) (*http.Request, error) {
	var body bytes.Buffer
	body.Grow(len(wav) + 1024)
	form := multipart.NewWriter(&body)
	fields := [][2]string{
		{"model", transcriptionModel},
		{"languages[]", "ru"},
		{"response_format", "json"},
	}
	for _, field := range fields {
		if err := form.WriteField(field[0], field[1]); err != nil {
			return nil, err
		}
	}
	file, err := form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="audio.wav"`},
		"Content-Type":        {"audio/wav"},
	})
	if err != nil {
		return nil, err
	}
	if _, err := file.Write(wav); err != nil {
		return nil, err
	}
	if err := form.Close(); err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, transcriptionsURL, &body)
	if err != nil {
		return nil, err
	}
	// The default transport cannot recreate a body for an automatic retry.
	request.GetBody = nil
	request.Header.Set("Content-Type", form.FormDataContentType())
	return request, nil
}
