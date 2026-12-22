package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
)

// Observe Location at the transport boundary, before net/http parses it or
// invokes CheckRedirect. This records rejected and malformed references too,
// without altering redirect admission, destination checks or TLS verification.
type feedRedirectTransport struct {
	base   http.RoundTripper
	refs   *feedReferenceEvidence
	retain func(*feedReferenceEvidence) error
}

func (t feedRedirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
	default:
		return resp, nil
	}
	if resp.StatusCode == http.StatusMovedPermanently || resp.StatusCode == http.StatusPermanentRedirect {
		t.refs.redirectPermanent = true
	} else {
		t.refs.redirectTemporary = true
	}
	var hop feedReferenceEvidence
	for _, raw := range resp.Header.Values("Location") {
		hop.protect(req.URL.String(), raw, feedLocator|feedAddress)
	}
	if len(hop.refs) == 0 && !hop.incomplete {
		return resp, nil
	}
	hop.add(req.URL.String(), feedLocator|feedAddress)
	for raw, kind := range hop.refs {
		t.refs.add(raw, kind)
	}
	t.refs.incomplete = t.refs.incomplete || hop.incomplete
	// Existing subscriptions must retain the observation even when a later
	// hop, response parse or generation check fails. Do not follow a newly
	// observed destination if protection could not be completed.
	if t.retain != nil {
		if err = t.retain(&hop); err != nil {
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			return nil, err
		}
	}
	return resp, nil
}

func observeFeedRedirects(client *checkedClient, refs *feedReferenceEvidence, retain func(*feedReferenceEvidence) error) *checkedClient {
	copy := *client
	h := *client.http
	base := h.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	h.Transport = feedRedirectTransport{base: base, refs: refs, retain: retain}
	copy.http = &h
	return &copy
}

// A redirect observation has privacy meaning even when its fetched source
// generation is stale. It cannot grant current acquisition authority. Reuse
// the existing private locator context and restriction mechanism; do not
// write a new journal or advance the accepted representation on a quiet poll.
func retainObservedFeedRedirects(ctx context.Context, c *catalogue, podcast string, refs *feedReferenceEvidence) error {
	finish, cancel := protectionCompletionContext(ctx)
	defer cancel()
	var needed bool
	err := c.read(finish, func(q *sql.Conn) error {
		restricted, e := contextRestricted(finish, q, podcast)
		if e != nil || restricted {
			return e
		}
		needed = refs.incomplete
		for raw, kind := range refs.refs {
			if needed {
				break
			}
			var exists bool
			if e = q.QueryRowContext(finish, `SELECT EXISTS(SELECT 1 FROM private_locators WHERE podcast_id=? AND value=? AND role IN (?,?))`, podcast, raw, kind.role(), locatorRoleFeed).Scan(&exists); e != nil {
				return e
			}
			needed = !exists
		}
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return errAcquisitionHeld // the subscription has been removed
	}
	if err == nil && !needed {
		return nil
	}
	if err == nil {
		err = c.write(finish, func(tx *sql.Tx) error {
			return retainFeedPrivacy(finish, tx, podcast, refs, feedControl{})
		})
		if errors.Is(err, sql.ErrNoRows) {
			return errAcquisitionHeld
		}
	}
	if err == nil {
		return nil
	}
	// Use a fresh bounded completion budget when an ordinary write rolls
	// back. If exact evidence cannot be retained, restrict descriptions.
	fallback, stop := protectionCompletionContext(ctx)
	defer stop()
	if e := c.write(fallback, func(tx *sql.Tx) error {
		var exists bool
		if e := tx.QueryRowContext(fallback, `SELECT EXISTS(SELECT 1 FROM podcasts WHERE podcast_id=?)`, podcast).Scan(&exists); e != nil || !exists {
			return e
		}
		return restrictMediaContext(fallback, tx, podcast, "locator-unqualified")
	}); e != nil {
		c.requireRecovery()
		return errCatalogueUncertain
	}
	return errOutboundFetch
}
