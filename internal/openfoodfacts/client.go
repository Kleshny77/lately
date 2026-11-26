package openfoodfacts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"lately/internal/nutrition"
)

const (
	sourceName      = "open_food_facts"
	sourceOrigin    = "https://world.openfoodfacts.org"
	productFields   = "code,product_name,brands,quantity,product_quantity,product_quantity_unit,nutrition"
	requestTimeout  = 5 * time.Second
	requestInterval = 5 * time.Second
	maxResponseSize = 128 * 1024
)

var (
	userAgentPattern = regexp.MustCompile(`^[^[:space:]/()]+/[^[:space:]/()]+ \(([^[:space:]()]+)\)$`)
	contactEmail     = regexp.MustCompile(`^[^@]+@[^@]+$`)
	processGate      = newRequestGate(requestInterval)
)

type Client struct {
	http      *http.Client
	userAgent string
	gate      *requestGate
}

func New(userAgent string) (*Client, error) {
	if !validUserAgent(userAgent) {
		return nil, errors.New("Open Food Facts User-Agent must include application, version and contact email or HTTPS URL")
	}
	return &Client{
		http: &http.Client{
			Timeout: requestTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Transport: &http.Transport{ForceAttemptHTTP2: true, IdleConnTimeout: time.Minute},
		},
		userAgent: userAgent,
		gate:      processGate,
	}, nil
}

func validUserAgent(userAgent string) bool {
	parts := userAgentPattern.FindStringSubmatch(userAgent)
	if parts == nil || strings.ContainsFunc(userAgent, unicode.IsControl) {
		return false
	}
	contact := parts[1]
	if !strings.Contains(contact, "://") {
		return contactEmail.MatchString(contact)
	}
	address, err := url.Parse(contact)
	return err == nil && address.Scheme == "https" && address.Hostname() != "" && address.User == nil
}

func (*Client) Name() string { return sourceName }

type productResponse struct {
	Code    string   `json:"code"`
	Status  string   `json:"status"`
	Product *product `json:"product"`
}

type product struct {
	Code                string          `json:"code"`
	Name                string          `json:"product_name"`
	Brands              string          `json:"brands"`
	Quantity            string          `json:"quantity"`
	ProductQuantity     json.RawMessage `json:"product_quantity"`
	ProductQuantityUnit string          `json:"product_quantity_unit"`
	Nutrition           struct {
		NoDataOnPackaging bool                `json:"no_nutrition_data_on_packaging"`
		InputSets         []nutritionInputSet `json:"input_sets"`
	} `json:"nutrition"`
}

func (c *Client) Lookup(ctx context.Context, identity nutrition.ProductIdentity) (nutrition.ExternalNutrientResult, error) {
	result := nutrition.ExternalNutrientResult{Source: c.Name(), Status: "identity_mismatch"}
	code, valid := nutrition.CanonicalProductGTIN(identity.GTIN)
	if !valid {
		return result, nil
	}
	result.SourceURL = sourceOrigin + "/product/" + code
	variant := identity.Variant
	if variant == nil || variant.PackageUnit != "g" || variant.PackageQuantityMilli <= 0 ||
		normalizedLabel(variant.Brand) == "" || normalizedLabel(variant.Name) == "" {
		return result, nil
	}
	query := url.Values{"fields": {productFields}}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceOrigin+"/api/v3.6/product/"+code+".json?"+query.Encode(), nil)
	if err != nil {
		return result, errors.New("could not construct Open Food Facts request")
	}
	request.Header.Set("User-Agent", c.userAgent)
	request.Header.Set("Accept", "application/json")
	if err := c.gate.acquire(ctx); err != nil {
		return result, err
	}
	defer c.gate.release()
	response, err := c.http.Do(request)
	if err != nil {
		if callerErr := ctx.Err(); callerErr != nil {
			return result, callerErr
		}
		return result, &nutrition.TemporaryNutrientSourceError{
			Err: errors.New("Open Food Facts request failed"),
		}
	}
	defer response.Body.Close()
	if err := ctx.Err(); err != nil {
		return result, err
	}
	switch response.StatusCode {
	case http.StatusNotFound:
		result.Status = "not_found"
		return result, nil
	case http.StatusOK:
	default:
		return result, productHTTPError(response.StatusCode, response.Header.Get("Retry-After"), time.Now())
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseSize+1))
	if callerErr := ctx.Err(); callerErr != nil {
		return result, callerErr
	}
	if len(body) > maxResponseSize {
		return result, errors.New("Open Food Facts response exceeds size limit")
	}
	if err != nil {
		return result, &nutrition.TemporaryNutrientSourceError{
			Err: errors.New("Open Food Facts response read failed"),
		}
	}
	var decoded productResponse
	if json.Unmarshal(body, &decoded) != nil || (decoded.Status != "success" && decoded.Status != "success_with_warnings") {
		return result, errors.New("invalid Open Food Facts response")
	}
	if decoded.Code != "" && !matchesGTIN(decoded.Code, code) {
		return result, nil
	}
	if decoded.Product == nil {
		return result, errors.New("invalid Open Food Facts product response")
	}
	item := decoded.Product
	if !matchesGTIN(item.Code, code) || !item.matchesVariant(variant) {
		return result, nil
	}
	result.SourceURL = sourceOrigin + "/product/" + item.Code
	result.Status = "no_supported_values"
	result.Nutrients = extractNutrients(item.Nutrition.InputSets, !item.Nutrition.NoDataOnPackaging)
	if len(result.Nutrients) > 0 {
		result.Status = "found"
	}
	return result, nil
}

func productHTTPError(status int, retryAfterHeader string, receivedAt time.Time) error {
	err := fmt.Errorf("Open Food Facts HTTP status %d", status)
	if status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || (status >= 500 && status <= 599) {
		delay, representable := parseRetryAfter(retryAfterHeader, receivedAt)
		if !representable {
			return err
		}
		return &nutrition.TemporaryNutrientSourceError{
			Err: err, RetryAfter: delay,
		}
	}
	return err
}

// An unrepresentable delay prevents automatic retry before the requested time.
// Invalid or elapsed hints leave the usual retry delay in place.
func parseRetryAfter(header string, receivedAt time.Time) (delay time.Duration, representable bool) {
	value := strings.TrimSpace(header)
	if value != "" && strings.IndexFunc(value, func(r rune) bool { return r < '0' || r > '9' }) == -1 {
		seconds, err := strconv.ParseUint(value, 10, 64)
		if err != nil || seconds > uint64(math.MaxInt64/time.Second) {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	at, err := http.ParseTime(value)
	if err != nil || !at.After(receivedAt) {
		return 0, true
	}
	delay = at.Sub(receivedAt)
	// Sub saturates if the requested delay cannot be represented.
	if receivedAt.Add(delay).Before(at) {
		return 0, false
	}
	return delay, true
}

type requestGate struct {
	active   chan struct{}
	interval time.Duration
	next     time.Time
}

func newRequestGate(interval time.Duration) *requestGate {
	return &requestGate{active: make(chan struct{}, 1), interval: interval}
}

func (g *requestGate) acquire(ctx context.Context) error {
	select {
	case g.active <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if duration := time.Until(g.next); duration > 0 {
		timer := time.NewTimer(duration)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	if err := ctx.Err(); err != nil {
		<-g.active
		return err
	}
	return nil
}

func (g *requestGate) release() {
	// A delay after the previous response also bounds the frequency of failed requests.
	g.next = time.Now().Add(g.interval)
	<-g.active
}
