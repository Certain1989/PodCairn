package podcairn

import (
	"context"
	"database/sql"
	"io"
)

// Collect complete results only in tests. Production paths use bounded
// iteration or a staged stream instead.
func catalogueIDs(ctx context.Context, c *catalogue) ([]string, error) {
	var ids []string
	e := c.read(ctx, func(conn *sql.Conn) error {
		return eachCatalogueID(ctx, conn, false, func(id string) error {
			ids = append(ids, id)
			return nil
		})
	})
	return ids, e
}

func buildCatalogueOPML(ctx context.Context, c *catalogue) ([]byte, error) {
	spool, e := stageCatalogueOPML(ctx, c, "")
	if e != nil {
		return nil, e
	}
	defer spool.close()
	r, e := spool.reader()
	if e != nil {
		return nil, e
	}
	return io.ReadAll(r)
}
