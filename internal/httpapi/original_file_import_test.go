package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"lately/internal/accounts"
	"lately/internal/nutrition"
)

const (
	originalDataFile = "original.bin"
	originalLinkFile = "link.json"
)

var (
	errOriginalTarget   = errors.New("original does not match the imported meal binding")
	errOriginalContent  = errors.New("original differs from the exported length or digest")
	errOriginalMetadata = errors.New("original differs from the exported name or MIME type")
	errOriginalConflict = errors.New("original conflicts with the existing bundle")
)

type originalFileLink struct {
	AccountID          string `json:"account_id"`
	SourceAttachmentID string `json:"source_attachment_id"`
	SourceMealID       string `json:"source_meal_id"`
	MealID             string `json:"meal_id"`
	Name               string `json:"name"`
	MIMEType           string `json:"mime_type"`
	SHA256             string `json:"sha256"`
	ByteCount          int    `json:"byte_count"`
}

type originalFileFixture struct {
	Meal    json.RawMessage  `json:"meal"`
	MealKey string           `json:"meal_key"`
	Link    originalFileLink `json:"link"`
	Data    []byte           `json:"data"`
}

func TestOriginalFileImportAfterRestart(t *testing.T) {
	config := testDatabase(t)
	fixture := readOriginalFileFixture(t)
	store, pool := openStore(t, config)
	handler := NewHandler(store, accounts.NewService(pool, testIdentityProvider{}, ""))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	ownerSession := decode[accounts.IssuedSession](t, exchange(t, handler, "original-fixture-owner",
		challengeForTest(t, handler).Nonce), http.StatusCreated)
	otherSession := decode[accounts.IssuedSession](t, exchange(t, handler, "original-fixture-other",
		challengeForTest(t, handler).Nonce), http.StatusCreated)
	if ownerSession.AccountID == "" || otherSession.AccountID == "" || ownerSession.AccountID == otherSession.AccountID {
		t.Fatal("expected two separate fixture accounts")
	}
	imported := postOriginalFixtureMeal(t, server, ownerSession.AccessToken, fixture.MealKey, fixture.Meal)
	sameAccountDecoy := postOriginalFixtureMeal(t, server, ownerSession.AccessToken, "synthetic-other-owner-meal", fixture.Meal)
	otherAccountDecoy := postOriginalFixtureMeal(t, server, otherSession.AccessToken, "synthetic-other-account-meal", fixture.Meal)
	if imported.ID == "" || imported.ID == sameAccountDecoy.ID || imported.ID == otherAccountDecoy.ID {
		t.Fatal("expected a unique imported meal UUID")
	}
	assertOriginalOwnerAccess(t, server, ownerSession, otherSession, imported, otherAccountDecoy)
	assertOriginalHTTP(t, server, ownerSession.AccessToken, http.MethodGet, "/v1/meals/"+sameAccountDecoy.ID,
		"", nil, http.StatusOK)

	// This binding comes from the source plan and the account-scoped response to its original meal command.
	link := fixture.Link
	link.AccountID, link.MealID = ownerSession.AccountID, imported.ID
	receiver := filepath.Join(t.TempDir(), "receiver")
	wrongTarget := link
	wrongTarget.MealID = sameAccountDecoy.ID
	wrongSource := link
	wrongSource.SourceMealID = "other-synthetic-source-meal"
	unknownTarget := link
	unknownTarget.MealID = "00000000-0000-4000-8000-000000000001"
	wrongName := link
	wrongName.Name = "../different-synthetic-name.png"
	wrongMIME := link
	wrongMIME.MIMEType = "application/pdf"
	changedBytes := bytes.Clone(fixture.Data)
	changedBytes[len(changedBytes)-1] ^= 1
	for _, test := range []struct {
		name  string
		token string
		link  originalFileLink
		data  []byte
		want  error
	}{
		{"another account with a working token", otherSession.AccessToken, link, fixture.Data, errOriginalTarget},
		{"existing wrong meal in the same account", ownerSession.AccessToken, wrongTarget, fixture.Data, errOriginalTarget},
		{"unknown meal UUID", ownerSession.AccessToken, unknownTarget, fixture.Data, errOriginalTarget},
		{"wrong source meal", ownerSession.AccessToken, wrongSource, fixture.Data, errOriginalTarget},
		{"different name", ownerSession.AccessToken, wrongName, fixture.Data, errOriginalMetadata},
		{"different MIME type", ownerSession.AccessToken, wrongMIME, fixture.Data, errOriginalMetadata},
		{"different bytes of the same length", ownerSession.AccessToken, link, changedBytes, errOriginalContent},
		{"truncated bytes", ownerSession.AccessToken, link, fixture.Data[:len(fixture.Data)-1], errOriginalContent},
	} {
		t.Run(test.name, func(t *testing.T) {
			created, err := saveSyntheticOriginal(t.Context(), server, receiver, test.token, link, test.link, test.data)
			if created || !errors.Is(err, test.want) {
				t.Fatalf("expected a rejected import, got created=%v error=%v", created, err)
			}
			if _, err := os.Stat(receiver); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rejected input created a recipient directory: %v", err)
			}
		})
	}

	created, err := saveSyntheticOriginal(t.Context(), server, receiver, ownerSession.AccessToken, link, link, fixture.Data)
	if err != nil || !created {
		t.Fatalf("publish original: created=%v error=%v", created, err)
	}
	assertSyntheticOriginal(t, receiver, link, fixture.Data)
	// An internally consistent new source snapshot still conflicts with the persisted pair under the same key.
	created, err = saveSyntheticOriginal(t.Context(), server, receiver, ownerSession.AccessToken, wrongName, wrongName, fixture.Data)
	if created || !errors.Is(err, errOriginalConflict) {
		t.Fatalf("changed metadata must not replace the original: created=%v error=%v", created, err)
	}
	assertSyntheticOriginal(t, receiver, link, fixture.Data)

	// Reopen the HTTP server and PostgreSQL pool on the same test schema.
	server.Close()
	pool.Close()
	store, pool = openStore(t, config)
	reopenedHandler := NewHandler(store, accounts.NewService(pool, testIdentityProvider{}, ""))
	reopened := httptest.NewServer(reopenedHandler)
	t.Cleanup(reopened.Close)
	freshOwner := decode[accounts.IssuedSession](t, exchange(t, reopenedHandler, "original-fixture-owner",
		challengeForTest(t, reopenedHandler).Nonce), http.StatusCreated)
	if freshOwner.AccountID != ownerSession.AccountID || freshOwner.AccessToken == "" || freshOwner.AccessToken == ownerSession.AccessToken {
		t.Fatal("expected a fresh session for the same owner after reopening")
	}
	assertOriginalOwnerAccess(t, reopened, freshOwner, otherSession, imported, otherAccountDecoy)
	assertSyntheticOriginal(t, receiver, link, fixture.Data)
	replayed := postOriginalFixtureMeal(t, reopened, freshOwner.AccessToken, fixture.MealKey, fixture.Meal)
	if !reflect.DeepEqual(replayed, imported) {
		t.Fatal("replay changed the imported meal UUID or state")
	}
	created, err = saveSyntheticOriginal(t.Context(), reopened, receiver, freshOwner.AccessToken, link, link, fixture.Data)
	if err != nil || created {
		t.Fatalf("exact replay must reuse the bundle: created=%v error=%v", created, err)
	}
	assertSyntheticOriginal(t, receiver, link, fixture.Data)
	t.Logf("verified one %d-byte original and one link after HTTP and pool reopen; exact replay kept one bundle", link.ByteCount)
}

func readOriginalFileFixture(t *testing.T) originalFileFixture {
	t.Helper()
	const source = `
from base64 import b64encode
import json
from demo_linked_import import prepare_plan
commands, attachment = prepare_plan()
print(json.dumps({
    'meal': commands['meal'], 'meal_key': commands['meal_key'],
    'link': {'source_attachment_id': attachment.source_id, 'source_meal_id': attachment.meal_source_id,
             'name': attachment.name, 'mime_type': attachment.mime_type, 'sha256': attachment.digest,
             'byte_count': attachment.size},
    'data': b64encode(attachment.data).decode('ascii'),
}))`
	command := exec.CommandContext(t.Context(), "python3", "-B", "-c", source)
	command.Dir = "../../scripts"
	output, err := command.Output()
	if err != nil {
		t.Fatalf("prepare synthetic original: %v", err)
	}
	var fixture originalFileFixture
	if err := json.Unmarshal(output, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.Link.SourceMealID != "synthetic-linked-meal" || fixture.Link.SourceAttachmentID != "synthetic-original" ||
		fixture.Link.MIMEType != "image/png" || fixture.Link.ByteCount != 69 || len(fixture.Data) != 69 ||
		fixture.Link.SHA256 != "e4b23a2bea3f4bac555d9f5a6ca03757da4a8ef0a6dea8f6ea894571aeb17043" || fixture.MealKey == "" {
		t.Fatal("unexpected synthetic source fixture")
	}
	return fixture
}

func originalImportHTTP(ctx context.Context, server *httptest.Server, token, method, path, operation string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, server.URL+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if len(body) != 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if operation != "" {
		req.Header.Set("Idempotency-Key", operation)
	}
	response, err := server.Client().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(response.Body)
	return response.StatusCode, payload, err
}

func assertOriginalHTTP(t *testing.T, server *httptest.Server, token, method, path, operation string, body []byte, want int) []byte {
	t.Helper()
	status, payload, err := originalImportHTTP(t.Context(), server, token, method, path, operation, body)
	if err != nil || status != want {
		t.Fatalf("%s %s: got status %d, want %d, error %v, response %s", method, path, status, want, err, payload)
	}
	return payload
}

func postOriginalFixtureMeal(t *testing.T, server *httptest.Server, token, key string, body []byte) nutrition.Meal {
	t.Helper()
	payload := assertOriginalHTTP(t, server, token, http.MethodPost, "/v1/meals", key, body, http.StatusCreated)
	var meal nutrition.Meal
	if err := json.Unmarshal(payload, &meal); err != nil {
		t.Fatal(err)
	}
	return meal
}

func assertOriginalOwnerAccess(t *testing.T, server *httptest.Server, owner, other accounts.IssuedSession, imported, otherMeal nutrition.Meal) {
	t.Helper()
	path := "/v1/meals/" + imported.ID
	payload := assertOriginalHTTP(t, server, owner.AccessToken, http.MethodGet, path, "", nil, http.StatusOK)
	var meal nutrition.Meal
	if err := json.Unmarshal(payload, &meal); err != nil || !reflect.DeepEqual(meal, imported) {
		t.Fatalf("owner did not read the imported meal: %+v, %v", meal, err)
	}
	assertOriginalHTTP(t, server, other.AccessToken, http.MethodGet, "/v1/meals/"+otherMeal.ID, "", nil, http.StatusOK)
	assertOriginalHTTP(t, server, other.AccessToken, http.MethodGet, path, "", nil, http.StatusNotFound)
}

func (link originalFileLink) bundle(root string) string {
	key := sha256.Sum256([]byte(link.AccountID + "\x00" + link.SourceAttachmentID))
	return filepath.Join(root, fmt.Sprintf("%x", key))
}

// saveSyntheticOriginal is a single-writer fixture. Rename publishes both sibling-staged files together.
func saveSyntheticOriginal(ctx context.Context, server *httptest.Server, root, token string, binding, link originalFileLink, data []byte) (bool, error) {
	if link.AccountID != binding.AccountID || link.SourceMealID != binding.SourceMealID || link.MealID != binding.MealID ||
		link.SourceAttachmentID != binding.SourceAttachmentID {
		return false, errOriginalTarget
	}
	if link.Name != binding.Name || link.MIMEType != binding.MIMEType {
		return false, errOriginalMetadata
	}
	if link.ByteCount != binding.ByteCount || link.SHA256 != binding.SHA256 || len(data) != binding.ByteCount ||
		fmt.Sprintf("%x", sha256.Sum256(data)) != binding.SHA256 {
		return false, errOriginalContent
	}
	status, _, err := originalImportHTTP(ctx, server, token, http.MethodGet, "/v1/meals/"+link.MealID, "", nil)
	if err != nil {
		return false, err
	}
	if status != http.StatusOK {
		return false, fmt.Errorf("%w: owner check got HTTP %d", errOriginalTarget, status)
	}
	encoded, err := json.Marshal(link)
	if err != nil {
		return false, err
	}
	bundle := link.bundle(root)
	if _, err := os.Stat(bundle); err == nil {
		return false, compareSyntheticOriginal(bundle, encoded, data)
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return false, err
	}
	stage, err := os.MkdirTemp(root, ".stage-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(stage)
	if err := os.WriteFile(filepath.Join(stage, originalDataFile), data, 0o600); err != nil {
		return false, err
	}
	if err := os.WriteFile(filepath.Join(stage, originalLinkFile), encoded, 0o600); err != nil {
		return false, err
	}
	if err := os.Rename(stage, bundle); err != nil {
		return false, err
	}
	return true, nil
}

func compareSyntheticOriginal(bundle string, link, data []byte) error {
	content, err := os.ReadFile(filepath.Join(bundle, originalDataFile))
	if err != nil {
		return err
	}
	metadata, err := os.ReadFile(filepath.Join(bundle, originalLinkFile))
	if err != nil {
		return err
	}
	if !bytes.Equal(content, data) || !bytes.Equal(metadata, link) {
		return errOriginalConflict
	}
	return nil
}

func assertSyntheticOriginal(t *testing.T, root string, link originalFileLink, data []byte) {
	t.Helper()
	bundle := link.bundle(root)
	groups, err := os.ReadDir(root)
	if err != nil || len(groups) != 1 || !groups[0].IsDir() || groups[0].Name() != filepath.Base(bundle) {
		t.Fatalf("expected one committed bundle: %v, %v", groups, err)
	}
	files, err := os.ReadDir(bundle)
	if err != nil || len(files) != 2 || files[0].Name() != originalLinkFile || files[1].Name() != originalDataFile {
		t.Fatalf("expected one file and one link: %v, %v", files, err)
	}
	for _, file := range files {
		info, err := file.Info()
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || strings.Contains(file.Name(), link.Name) {
			t.Fatalf("unexpected bundle file: %v, %v", file, err)
		}
	}
	encoded, err := json.Marshal(link)
	if err != nil {
		t.Fatal(err)
	}
	if err := compareSyntheticOriginal(bundle, encoded, data); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(filepath.Join(bundle, originalDataFile))
	if err != nil || len(saved) != link.ByteCount || fmt.Sprintf("%x", sha256.Sum256(saved)) != link.SHA256 {
		t.Fatalf("saved original did not match the export size or SHA-256: %v", err)
	}
}
