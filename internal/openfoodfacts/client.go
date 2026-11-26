package openfoodfacts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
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
	userAgentPattern = regexp.MustCompile(`^[^[:space:]/()]+/[^[:space:]/()]+ \([^[:space:]@()]+@[^[:space:]@()]+\)$`)
	processGate      = newRequestGate(requestInterval)
)

type Client struct {
	http      *http.Client
	userAgent string
	gate      *requestGate
}

func New(userAgent string) (*Client, error) {
	if strings.ContainsFunc(userAgent, unicode.IsControl) || !userAgentPattern.MatchString(userAgent) {
		return nil, errors.New("Open Food Facts User-Agent must include application, version and contact email")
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
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, errors.New("Open Food Facts request failed")
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusNotFound:
		result.Status = "not_found"
		return result, nil
	case http.StatusOK:
	default:
		return result, fmt.Errorf("Open Food Facts HTTP status %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseSize+1))
	if err != nil || len(body) > maxResponseSize {
		return result, errors.New("could not read bounded Open Food Facts response")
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
