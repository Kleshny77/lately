//go:build unix

package nutrition

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"syscall"
	"testing"
	"time"
)

var backupAPIAddress = regexp.MustCompile(`(?m)API listening on (127\.0\.0\.1:([1-9][0-9]{0,4}))$`)

func buildBackupTestAPI(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "server")
	command := exec.CommandContext(ctx, "go", "build", "-o", binary, "./cmd/server")
	command.Dir = root
	command.Env = []string{"GOENV=off", "GOWORK=off", "GOTOOLCHAIN=local"}
	for _, name := range []string{"PATH", "HOME", "GOCACHE", "GOMODCACHE"} {
		if value, exists := os.LookupEnv(name); exists {
			command.Env = append(command.Env, name+"="+value)
		}
	}
	command.WaitDelay = 5 * time.Second
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build restored API binary: %v\n%s", err, output)
	}
	return binary
}

func startBackupTestAPI(t *testing.T, ctx context.Context, binary string, target backupTestCluster, credential string) string {
	t.Helper()
	logPath := filepath.Join(target.dir, "api.log")
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(binary)
	command.Dir = target.dir
	command.Env = []string{
		"DAILY_DATABASE_URL=" + target.connectionSettings(backupTestTargetDB),
		"DAILY_AUTH_MODE=development",
		"DAILY_DEV_TOKEN=" + credential,
		"DAILY_HTTP_ADDR=127.0.0.1:0",
	}
	command.Stdout, command.Stderr = logFile, logFile
	err = command.Start()
	_ = logFile.Close()
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	var exitErr error
	go func() {
		exitErr = command.Wait()
		close(exited)
	}()
	// This cleanup runs first, while the restored PostgreSQL is still available.
	t.Cleanup(func() {
		if err := command.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("stop restored API: %v", err)
		}
		select {
		case <-exited:
			if exitErr != nil {
				t.Errorf("restored API exited with %v", exitErr)
			}
		case <-time.After(8 * time.Second):
			t.Error("restored API did not shut down after SIGTERM")
			if err := command.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("force stop restored API: %v", err)
			}
			select {
			case <-exited:
			case <-time.After(5 * time.Second):
				t.Errorf("could not confirm exit of restored API (PID %d)", command.Process.Pid)
			}
		}
	})

	startup, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	retry := time.NewTicker(25 * time.Millisecond)
	defer retry.Stop()
	logReader, err := os.Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logReader.Close()
	for {
		if _, err := logReader.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		const logLimit = 64 << 10
		output, err := io.ReadAll(io.LimitReader(logReader, logLimit+1))
		if err != nil {
			t.Fatal(err)
		}
		if len(output) > logLimit {
			t.Fatal("restored API exceeded its startup log limit")
		}
		if match := backupAPIAddress.FindSubmatch(output); match != nil {
			port, err := strconv.Atoi(string(match[2]))
			if err != nil || port > 65535 {
				t.Fatal("restored API reported an invalid local port")
			}
			return "http://" + string(match[1])
		}
		select {
		case <-exited:
			t.Fatalf("restored API exited during startup: %v\n%s", exitErr,
				bytes.ReplaceAll(output, []byte(credential), []byte("[redacted]")))
		case <-startup.Done():
			t.Fatalf("restored API was not ready: %v", startup.Err())
		case <-retry.C:
		}
	}
}

func verifyRestoredBackupAPI(t *testing.T, ctx context.Context, binary string, target backupTestCluster, fixture backupTestFixture) {
	t.Helper()
	credential := rand.Text()
	origin := startBackupTestAPI(t, ctx, binary, target, credential)
	client := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		Timeout:   3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	token := ""
	request := func(method, path string, payload []byte, wantStatus int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, origin+path, bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		response, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer response.Body.Close()
		if response.StatusCode != wantStatus {
			t.Fatalf("%s %s returned HTTP %d; want %d", method, path, response.StatusCode, wantStatus)
		}
		const limit = 1 << 20
		body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
		if err != nil || len(body) > limit {
			t.Fatalf("%s %s: failed to read bounded body: %v", method, path, err)
		}
		return body
	}
	login, err := json.Marshal(map[string]string{"credential": credential})
	if err != nil {
		t.Fatal(err)
	}
	var session struct {
		AccountID   string `json:"account_id"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(request(http.MethodPost, "/v1/auth/sessions", login, http.StatusCreated), &session); err != nil ||
		session.AccountID != backupTestAccount || session.AccessToken == "" {
		t.Fatal("restored API did not issue a development session")
	}
	token = session.AccessToken

	const snapshotPath = "/v1/sync/snapshot"
	mealPath := "/v1/meals/" + fixture.current.ID
	reads := []struct {
		path string
		want any
	}{
		{snapshotPath, SyncSnapshot{Cursor: 2, Meals: []Meal{fixture.current}}},
		{"/v1/sync/changes?after=0", SyncPage{Cursor: 2, Changes: []SyncChange{
			{Cursor: 1, Kind: syncUpsert, MealID: fixture.original.ID, Meal: &fixture.original},
			{Cursor: 2, Kind: syncUpsert, MealID: fixture.current.ID, Meal: &fixture.current},
		}}},
		{mealPath, fixture.current},
		{mealPath + "/revisions", []Meal{fixture.original, fixture.current}},
		{"/v1/nutrition/days/" + backupTestDate, Summary{
			Date: backupTestDate, MealCount: 1, ProteinCount: 1, KnownProtein: new(int64(12000)),
			TotalProteinMg: &AmountRange{Min: 12000, Max: 12000},
		}},
		{"/v1/receipts/" + fixture.receipt.ID, fixture.receipt},
		{"/v1/inventory/lots/" + fixture.lot.ID, fixture.lot},
		{"/v1/inventory/counts/" + fixture.count.ID, fixture.count},
		{"/v1/products/" + fixture.product.ID + "/package-readings/" + fixture.reading.ID, fixture.reading},
	}
	for _, read := range reads {
		expectBackupAPIJSON(t, read.path, request(http.MethodGet, read.path, nil, http.StatusOK), read.want)
	}
	request(http.MethodDelete, "/v1/auth/session", nil, http.StatusNoContent)
	request(http.MethodGet, snapshotPath, nil, http.StatusUnauthorized)
}

func expectBackupAPIJSON(t *testing.T, path string, body []byte, expected any) {
	t.Helper()
	wantBody, err := json.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	decode := func(data []byte) any {
		t.Helper()
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			t.Fatalf("decode restored HTTP response for %s: %v", path, err)
		}
		if _, err := decoder.Token(); err != io.EOF {
			t.Fatalf("expected one JSON value for %s", path)
		}
		return value
	}
	if !reflect.DeepEqual(decode(body), decode(wantBody)) {
		t.Fatalf("restored HTTP response for %s differs from fixture\ngot: %s\nwant: %s", path, body, wantBody)
	}
}
