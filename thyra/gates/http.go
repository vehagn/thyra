package gates

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

func validateHTTP(g Gate) error {
	if !strings.HasPrefix(g.URL, "http://") && !strings.HasPrefix(g.URL, "https://") {
		return errors.New("http needs an http:// or https:// url")
	}

	return nil
}

func checkHTTP(ctx context.Context, c *Checker, g Gate) (string, error) {
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}

	want := g.ExpectStatus
	if want == 0 {
		want = http.StatusOK
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.URL, nil)
	if err != nil {
		return "", err
	}

	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != want {
		return "", fmt.Errorf("%s answered %d, want %d", g.URL, resp.StatusCode, want)
	}

	return fmt.Sprintf("%s answered %d", g.URL, resp.StatusCode), nil
}
