package podcairn

import (
	"context"
	"database/sql"
	"net/http"
	"time"
)

// Ancillary redirect context must obey the same durable confidentiality
// barrier as audio. No body is published while observed destinations have
// uncertain retention, and a crash cannot silently restore metadata trust.
func fetchAncillary(ctx context.Context, c *catalogue, client HTTPClient, podcast, locator string, timeout time.Duration) (*http.Response, error) {
	return fetchAncillaryScoped(ctx, c, client, podcast, locator, timeout, FeedValidators{})
}
func fetchAncillaryScoped(ctx context.Context, c *catalogue, client HTTPClient, podcast, locator string, timeout time.Duration, validators FeedValidators) (*http.Response, error) {
	if c.version < 4 {
		return fetchURL(client, locator, timeout)
	}
	if e := c.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET held_reason='ancillary-fetch' WHERE podcast_id=? AND held_reason IS NULL AND paused=0`, podcast))
	}); e != nil {
		return nil, e
	}
	incomplete := false
	protected := mediaProtectionClient(ctx, c, podcast, client, nil, &incomplete)
	var resp *http.Response
	var fetchErr error
	if validators == (FeedValidators{}) {
		resp, fetchErr = fetchURL(protected, locator, timeout)
	} else {
		req, e := http.NewRequest(http.MethodGet, locator, nil)
		if e != nil {
			fetchErr = errOutboundPolicy
		} else if checked, ok := protected.(*checkedClient); ok {
			resp, fetchErr = checked.doScoped(req, timeout, validators)
		} else {
			req.Header.Set("If-None-Match", validators.ETag)
			req.Header.Set("If-Modified-Since", validators.LastModified)
			resp, fetchErr = protected.Do(req)
		}
	}
	fail := func() (*http.Response, error) {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		c.requireRecovery()
		return nil, errCatalogueUncertain
	}
	if incomplete {
		return fail()
	}
	if fetchErr == nil {
		if resp == nil || resp.Body == nil {
			return fail()
		}
		values, e := mediaEffectiveLocators(resp, locator)
		if e != nil {
			return fail()
		}
		if e = retainMediaProtection(ctx, c, podcast, values...); e != nil {
			return fail()
		}
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if e := c.write(finish, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(finish, `UPDATE podcasts SET held_reason=NULL WHERE podcast_id=? AND held_reason='ancillary-fetch'`, podcast))
	}); e != nil {
		return fail()
	}
	return resp, fetchErr
}
