package fooddatacentral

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

	"lately/internal/nutrition"
)

const (
	sourceName      = "usda_food_data_central"
	apiOrigin       = "https://api.nal.usda.gov"
	productOrigin   = "https://fdc.nal.usda.gov/food-details/"
	requestTimeout  = 4 * time.Second
	lookupTimeout   = 8 * time.Second
	maxResponseSize = 256 * 1024
	searchPageSize  = 12
	// USDA documents an hour-long block when the request quota is exceeded.
	defaultRateLimitDelay = time.Hour
)

var apiKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

var _ nutrition.ExternalNutrientSource = (*Client)(nil)

type Client struct {
	http   *http.Client
	origin string
	apiKey string
	budget requestBudget
	now    func() time.Time
}

func New(apiKey string) (*Client, error) {
	if !apiKeyPattern.MatchString(apiKey) {
		return nil, errors.New("USDA FoodData Central API key is missing or invalid")
	}
	return &Client{
		http: &http.Client{
			Timeout: requestTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Transport: &http.Transport{ForceAttemptHTTP2: true, IdleConnTimeout: time.Minute},
		},
		origin: apiOrigin,
		apiKey: apiKey,
		now:    time.Now,
	}, nil
}

func (*Client) Name() string { return sourceName }

func (c *Client) Lookup(ctx context.Context, identity nutrition.ProductIdentity) (nutrition.ExternalNutrientResult, error) {
	result := nutrition.ExternalNutrientResult{Source: c.Name(), Status: "identity_mismatch"}
	code, valid := nutrition.CanonicalProductGTIN(identity.GTIN)
	variant := identity.Variant
	if !valid || variant == nil || variant.PackageUnit != "g" || variant.PackageQuantityMilli <= 0 ||
		normalizeLabel(variant.Brand) == "" || normalizeLabel(variant.Name) == "" {
		return result, nil
	}

	lookupCtx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	query := url.Values{
		"query":      {equivalentGTINQuery(code)},
		"dataType":   {"Branded"},
		"pageNumber": {"1"},
		"pageSize":   {strconv.Itoa(searchPageSize)},
	}
	var search searchPage
	found, err := c.get(lookupCtx, "/fdc/v1/foods/search", query, &search)
	if err != nil || ctx.Err() != nil {
		return result, lookupError(ctx, err)
	}
	if !found || !search.valid() {
		return result, errors.New("invalid USDA FoodData Central search response")
	}
	if !search.complete() {
		return result, nil
	}
	revision, ambiguous := search.latestExactRevision(code, time.Now().UTC().Truncate(24*time.Hour))
	if ambiguous {
		return result, nil
	}
	if revision == nil {
		result.Status = "not_found"
		return result, nil
	}
	var detail brandedFood
	id := strconv.FormatInt(revision.id, 10)
	found, err = c.get(lookupCtx, "/fdc/v1/food/"+id, url.Values{"format": {"full"}}, &detail)
	if err != nil || ctx.Err() != nil {
		return result, lookupError(ctx, err)
	}
	if !found {
		result.Status = "not_found"
		return result, nil
	}
	if detail.ID <= 0 || detail.DataType == "" || normalizeLabel(detail.Description) == "" {
		return result, errors.New("invalid USDA FoodData Central product response")
	}
	if !detail.matchesCurrentRevision(*revision, code, variant) {
		return result, nil
	}
	result.SourceURL = productOrigin + id + "/nutrients"
	result.Status = "no_supported_values"
	result.Nutrients = detail.extractNutrients(variant.PackageQuantityMilli)
	if len(result.Nutrients) != 0 {
		result.Status = "found"
	}
	return result, nil
}

func lookupError(callerCtx context.Context, err error) error {
	if callerErr := callerCtx.Err(); callerErr != nil {
		return callerErr
	}
	return err
}

// USDA searches the submitted digits. A single bounded query covers equivalent zero-padded encodings.
func equivalentGTINQuery(canonical string) string {
	var alternatives []string
	for _, length := range []int{8, 12, 13, 14} {
		prefix := canonical[:len(canonical)-length]
		if strings.Trim(prefix, "0") == "" {
			alternatives = append(alternatives, canonical[len(prefix):])
		}
	}
	return strings.Join(alternatives, " OR ")
}

func (c *Client) get(ctx context.Context, path string, query url.Values, target any) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := c.cooldownError(); err != nil {
		return false, err
	}
	query.Set("api_key", c.apiKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.origin+path+"?"+query.Encode(), nil)
	if err != nil {
		return false, errors.New("could not construct USDA FoodData Central request")
	}
	req.Header.Set("Accept", "application/json")
	response, err := c.http.Do(req)
	if err != nil {
		return false, &nutrition.TemporaryNutrientSourceError{Err: errors.New("USDA FoodData Central request failed")}
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusNotFound:
		return false, nil
	case http.StatusOK:
	default:
		now := c.now()
		err := responseError(response.StatusCode, response.Header.Get("Retry-After"), now)
		var temporary *nutrition.TemporaryNutrientSourceError
		if response.StatusCode == http.StatusTooManyRequests && errors.As(err, &temporary) {
			temporary.RetryAfter = c.budget.pause(now, temporary.RetryAfter)
		}
		return false, err
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseSize+1))
	if len(body) > maxResponseSize {
		return false, errors.New("USDA FoodData Central response exceeds size limit")
	}
	if err != nil {
		return false, &nutrition.TemporaryNutrientSourceError{Err: errors.New("USDA FoodData Central response read failed")}
	}
	if json.Unmarshal(body, target) != nil {
		return false, errors.New("invalid USDA FoodData Central response")
	}
	return true, nil
}

func responseError(status int, retryAfter string, now time.Time) error {
	err := fmt.Errorf("USDA FoodData Central HTTP status %d", status)
	if status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || (status >= 500 && status <= 599) {
		if delay, supported := retryDelay(retryAfter, now); supported {
			if status == http.StatusTooManyRequests && delay == 0 {
				delay = defaultRateLimitDelay
			}
			return &nutrition.TemporaryNutrientSourceError{Err: err, RetryAfter: delay}
		}
	}
	return err
}

func retryDelay(header string, now time.Time) (time.Duration, bool) {
	value := strings.TrimSpace(header)
	if value != "" && strings.IndexFunc(value, func(r rune) bool { return r < '0' || r > '9' }) == -1 {
		seconds, err := strconv.ParseUint(value, 10, 64)
		if err != nil || seconds > uint64(math.MaxInt64/time.Second) {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	at, err := http.ParseTime(value)
	if err != nil || !at.After(now) {
		return 0, true
	}
	delay := at.Sub(now)
	// Sub saturates when the upstream delay cannot be scheduled.
	return delay, !now.Add(delay).Before(at)
}
