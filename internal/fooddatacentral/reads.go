package fooddatacentral

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"

	"lately/internal/nutrition"
)

type httpRead struct {
	body  []byte
	found bool
}

func (c *Client) read(ctx context.Context, path string, query url.Values) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if err := c.cooldownError(); err != nil {
		return nil, false, err
	}
	query = maps.Clone(query)
	if query == nil {
		query = make(url.Values)
	}
	query.Set("api_key", c.apiKey)
	requestURL := c.origin + path + "?" + query.Encode()
	result := c.reads.DoChan(requestURL, func() (any, error) {
		// A caller owns its wait, not the shared HTTP request. The separate
		// deadline still bounds work if every caller has stopped waiting.
		requestCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
		defer cancel()
		return c.request(requestCtx, requestURL)
	})
	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case response := <-result:
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if response.Err != nil {
			return nil, false, response.Err
		}
		read := response.Val.(httpRead)
		// Decoding and variant/pack checks belong to each lookup. In
		// particular, a custom JSON decoder cannot mutate another waiter's bytes.
		return bytes.Clone(read.body), read.found, nil
	}
}

func (c *Client) request(ctx context.Context, requestURL string) (httpRead, error) {
	if err := c.cooldownError(); err != nil {
		return httpRead{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return httpRead{}, errors.New("could not construct USDA FoodData Central request")
	}
	req.Header.Set("Accept", "application/json")
	response, err := c.http.Do(req)
	if err != nil {
		return httpRead{}, &nutrition.TemporaryNutrientSourceError{Err: errors.New("USDA FoodData Central request failed")}
	}
	defer response.Body.Close()

	switch response.StatusCode {
	case http.StatusNotFound:
		return httpRead{}, nil
	case http.StatusOK:
	default:
		now := c.now()
		err := responseError(response.StatusCode, response.Header.Get("Retry-After"), now)
		var temporary *nutrition.TemporaryNutrientSourceError
		if response.StatusCode == http.StatusTooManyRequests && errors.As(err, &temporary) {
			temporary.RetryAfter = c.budget.pause(now, temporary.RetryAfter)
		}
		return httpRead{}, err
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseSize+1))
	if len(body) > maxResponseSize {
		return httpRead{}, errors.New("USDA FoodData Central response exceeds size limit")
	}
	if err != nil {
		return httpRead{}, &nutrition.TemporaryNutrientSourceError{Err: errors.New("USDA FoodData Central response read failed")}
	}
	return httpRead{body: body, found: true}, nil
}
