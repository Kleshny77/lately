package fooddatacentral

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"lately/internal/nutrition"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func responseWithBody(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func clientForTransport(t *testing.T, transport roundTripFunc) *Client {
	t.Helper()
	client, err := New(testAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport = transport
	return client
}

func encodeBody(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestConcurrentEquivalentBarcodesShareReadsButMatchVariantsIndividually(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		searchGate, detailGate := make(chan struct{}), make(chan struct{})
		day := time.Now().UTC().AddDate(-1, 0, 0).Format(time.DateOnly)
		hit, detail := testSearchHit(testID, testUPC), testDetail()
		hit["publishedDate"], detail["publicationDate"] = day, day
		detail["foodUpdateLog"] = nil
		searchBody, detailBody := encodeBody(t, testSearchPage(hit)), encodeBody(t, detail)
		var searches, details atomic.Int32
		client := clientForTransport(t, func(r *http.Request) (*http.Response, error) {
			gate, body := searchGate, searchBody
			switch r.URL.Path {
			case "/fdc/v1/foods/search":
				searches.Add(1)
			case "/fdc/v1/food/70001":
				details.Add(1)
				gate, body = detailGate, detailBody
			default:
				t.Errorf("unexpected request path %s", r.URL.Path)
			}
			select {
			case <-gate:
				return responseWithBody(http.StatusOK, body), nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		})
		type outcome struct {
			result nutrition.ExternalNutrientResult
			err    error
		}
		good, wrongPack := testIdentity(), testIdentity()
		good.GTIN = testUPC
		wrongPack.Variant.PackageQuantityMilli = 500_000
		out := []chan outcome{make(chan outcome, 1), make(chan outcome, 1)}
		for i, identity := range []nutrition.ProductIdentity{good, wrongPack} {
			go func() {
				result, err := client.Lookup(t.Context(), identity)
				out[i] <- outcome{result, err}
			}()
		}
		synctest.Wait()
		if searches.Load() != 1 || details.Load() != 0 {
			t.Fatalf("pending searches=%d details=%d, want1 and0", searches.Load(), details.Load())
		}
		close(searchGate)
		synctest.Wait()
		if searches.Load() != 1 || details.Load() != 1 {
			t.Fatalf("pending searches=%d details=%d, want1 each", searches.Load(), details.Load())
		}
		close(detailGate)
		synctest.Wait()
		matched, rejected := <-out[0], <-out[1]
		if matched.err != nil || matched.result.Status != "found" || len(matched.result.Nutrients) != 1 ||
			rejected.err != nil || rejected.result.Status != "identity_mismatch" || len(rejected.result.Nutrients) != 0 {
			t.Fatalf("matching lookup=%+v; different package=%+v", matched, rejected)
		}
		// Completed HTTP reads are not a product or result cache.
		if result, err := client.Lookup(t.Context(), good); err != nil || result.Status != "found" {
			t.Fatalf("subsequent lookup=%+v,%v", result, err)
		}
		if searches.Load() != 2 || details.Load() != 2 {
			t.Fatalf("completed reads reused: searches=%d details=%d", searches.Load(), details.Load())
		}
	})
}

func TestCancelingFirstWaiterDoesNotCancelAnother(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		var calls atomic.Int32
		var requestCtx context.Context
		client := clientForTransport(t, func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			requestCtx = r.Context()
			select {
			case <-gate:
				return responseWithBody(http.StatusOK, `{"value":7}`), nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		})
		firstCtx, cancel := context.WithCancel(t.Context())
		first, second := make(chan error, 1), make(chan error, 1)
		go func() {
			var value any
			_, err := client.get(firstCtx, "/same", nil, &value)
			first <- err
		}()
		synctest.Wait()
		var received map[string]int
		go func() {
			_, err := client.get(t.Context(), "/same", nil, &received)
			second <- err
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled caller=%v", err)
		}
		if calls.Load() != 1 || requestCtx.Err() != nil {
			t.Fatalf("shared work canceled or duplicated: calls=%d err=%v", calls.Load(), requestCtx.Err())
		}
		close(gate)
		synctest.Wait()
		if err := <-second; err != nil || received["value"] != 7 {
			t.Fatalf("other waiter=%v, data=%v", err, received)
		}
	})
}

func TestSharedWorkKeepsProductionTimeoutWhenAllWaitersLeave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		finished := make(chan struct{})
		var requestCtx context.Context
		client := clientForTransport(t, func(r *http.Request) (*http.Response, error) {
			if calls.Add(1) > 1 {
				return responseWithBody(http.StatusOK, `{}`), nil
			}
			requestCtx = r.Context()
			<-r.Context().Done()
			close(finished)
			return nil, r.Context().Err()
		})
		ctx, cancel := context.WithCancel(t.Context())
		out := make(chan error, 2)
		for range 2 {
			go func() {
				var target any
				_, err := client.get(ctx, "/same", nil, &target)
				out <- err
			}()
		}
		synctest.Wait()
		deadline, ok := requestCtx.Deadline()
		if !ok || deadline.Sub(time.Now()) != requestTimeout {
			t.Fatalf("shared deadline=%v,%t", deadline, ok)
		}
		cancel()
		synctest.Wait()
		for range 2 {
			if err := <-out; !errors.Is(err, context.Canceled) {
				t.Fatalf("caller=%v", err)
			}
		}
		if requestCtx.Err() != nil {
			t.Fatal("caller cancellation ended the shared request")
		}
		start := time.Now()
		<-finished
		synctest.Wait()
		if time.Since(start) != requestTimeout || !errors.Is(requestCtx.Err(), context.DeadlineExceeded) {
			t.Fatalf("unobserved work exceeded its bound: elapsed=%s err=%v", time.Since(start), requestCtx.Err())
		}
		var target any
		if _, err := client.get(t.Context(), "/same", nil, &target); err != nil || calls.Load() != 2 {
			t.Fatalf("completed failed read cached: calls=%d err=%v", calls.Load(), err)
		}
	})
}

func TestDifferentHTTPReadsRemainIndependent(t *testing.T) {
	for _, different := range []struct {
		name, firstPath, secondPath string
		firstQuery, secondQuery     url.Values
	}{
		{"barcodes", "/fdc/v1/foods/search", "/fdc/v1/foods/search", url.Values{"query": {testGTIN}}, url.Values{"query": {"4006381333931"}}},
		{"detail IDs", "/fdc/v1/food/70001", "/fdc/v1/food/70002", nil, nil},
	} {
		t.Run(different.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := make(chan struct{})
				var calls atomic.Int32
				client := clientForTransport(t, func(r *http.Request) (*http.Response, error) {
					calls.Add(1)
					if r.URL.Path == different.firstPath && r.URL.Query().Get("query") == different.firstQuery.Get("query") {
						select {
						case <-gate:
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
					}
					return responseWithBody(http.StatusOK, `{}`), nil
				})
				first := make(chan error, 1)
				go func() {
					var target any
					_, err := client.get(t.Context(), different.firstPath, different.firstQuery, &target)
					first <- err
				}()
				synctest.Wait()
				var target any
				if _, err := client.get(t.Context(), different.secondPath, different.secondQuery, &target); err != nil || calls.Load() != 2 {
					t.Fatalf("independent request blocked: calls=%d err=%v", calls.Load(), err)
				}
				close(gate)
				synctest.Wait()
				if err := <-first; err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestConcurrentHTTPFailuresAndLimitsAreSharedWithoutCaching(t *testing.T) {
	for _, test := range []struct {
		name, body string
		status     int
		found      bool
		wantError  bool
	}{
		{"missing detail", "", http.StatusNotFound, false, false},
		{"unavailable", "", http.StatusServiceUnavailable, false, true},
		{"oversize", strings.Repeat("x", maxResponseSize+1), http.StatusOK, false, true},
		{"invalid JSON", "{", http.StatusOK, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := make(chan struct{})
				var calls atomic.Int32
				client := clientForTransport(t, func(*http.Request) (*http.Response, error) {
					calls.Add(1)
					<-gate
					return responseWithBody(test.status, test.body), nil
				})
				type outcome struct {
					found bool
					err   error
				}
				out := make(chan outcome, 2)
				for range 2 {
					go func() {
						var target any
						found, err := client.get(t.Context(), "/same", nil, &target)
						out <- outcome{found, err}
					}()
				}
				synctest.Wait()
				if calls.Load() != 1 {
					t.Fatalf("concurrent calls=%d, want1", calls.Load())
				}
				close(gate)
				synctest.Wait()
				for range 2 {
					result := <-out
					if result.found != test.found || (result.err != nil) != test.wantError {
						t.Fatalf("shared result=%+v", result)
					}
				}
				var target any
				_, _ = client.get(t.Context(), "/same", nil, &target)
				if calls.Load() != 2 {
					t.Fatalf("completed failure cached: calls=%d", calls.Load())
				}
			})
		})
	}
}

type mutatingJSON struct{ mutated chan struct{} }

func (m *mutatingJSON) UnmarshalJSON(data []byte) error {
	for i := range data {
		data[i] = '!'
	}
	close(m.mutated)
	return nil
}

type waitingJSON struct {
	mutated <-chan struct{}
	value   map[string]int
}

func (w *waitingJSON) UnmarshalJSON(data []byte) error {
	<-w.mutated
	return json.Unmarshal(data, &w.value)
}

func TestEachWaiterReceivesItsOwnRawBytesAndQueryIsUnchanged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate, mutated := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		client := clientForTransport(t, func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			<-gate
			return responseWithBody(http.StatusOK, `{"value":7}`), nil
		})
		query := url.Values{"format": {"full"}}
		out := make(chan error, 2)
		go func() {
			_, err := client.get(t.Context(), "/same", query, &mutatingJSON{mutated})
			out <- err
		}()
		reader := &waitingJSON{mutated: mutated}
		go func() {
			_, err := client.get(t.Context(), "/same", query, reader)
			out <- err
		}()
		synctest.Wait()
		close(gate)
		synctest.Wait()
		for range 2 {
			if err := <-out; err != nil {
				t.Fatalf("waiter bytes were not independent: %v", err)
			}
		}
		if calls.Load() != 1 || reader.value["value"] != 7 || !reflect.DeepEqual(query, url.Values{"format": {"full"}}) {
			t.Fatalf("calls=%d value=%v query=%v", calls.Load(), reader.value, query)
		}
	})
}

func TestConcurrent429StartsSharedCooldownWithoutMoreHTTPReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		var calls atomic.Int32
		client := clientForTransport(t, func(*http.Request) (*http.Response, error) {
			if calls.Add(1) > 1 {
				return responseWithBody(http.StatusOK, `{}`), nil
			}
			<-gate
			r := responseWithBody(http.StatusTooManyRequests, "")
			r.Header.Set("Retry-After", "60")
			return r, nil
		})
		out := make(chan error, 2)
		for range 2 {
			go func() {
				var target any
				_, err := client.get(t.Context(), "/same", nil, &target)
				out <- err
			}()
		}
		synctest.Wait()
		close(gate)
		synctest.Wait()
		for range 2 {
			requireRetryDelay(t, <-out, time.Minute)
		}
		var target any
		_, err := client.get(t.Context(), "/different", nil, &target)
		requireRetryDelay(t, err, time.Minute)
		if calls.Load() != 1 {
			t.Fatalf("cooldown HTTP calls=%d, want1", calls.Load())
		}
		time.Sleep(time.Minute)
		if _, err := client.get(t.Context(), "/same", nil, &target); err != nil || calls.Load() != 2 {
			t.Fatalf("expired cooldown: calls=%d err=%v", calls.Load(), err)
		}
	})
}
