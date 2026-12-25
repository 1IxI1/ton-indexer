package crud

import (
	"bytes"
	"cmp"
	"fmt"
	"log"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/rowdata"
)

type jettonEventKey struct {
	now, lt int64
	hash    [32]byte
	height  int32
}

// Match jettonEventOrder, including PostgreSQL's byte order for tonhash.
func (k jettonEventKey) compare(other jettonEventKey, w routeWindow) int {
	if w.sortDesc {
		k, other = other, k
	}
	if w.orderByNow && k.now != other.now {
		return cmp.Compare(k.now, other.now)
	}
	return cmp.Or(cmp.Compare(k.lt, other.lt), bytes.Compare(k.hash[:], other.hash[:]), cmp.Compare(k.height, other.height))
}

type jettonPageKeys struct {
	hashes    pgtype.FlatArray[[32]byte]
	lts       []int64
	heights   []int32
	positions []int
}

func (p *jettonPageKeys) add(k jettonEventKey, pos int) {
	p.hashes = append(p.hashes, k.hash)
	p.lts = append(p.lts, k.lt)
	p.heights = append(p.heights, k.height)
	p.positions = append(p.positions, pos)
}

// Stream the two ordered prefixes. Only keys on the requested page are retained,
// even for large offsets. Equal keys consume both rows and use the hot copy.
func mergeJettonKeys(hot, cold pgx.Rows, w routeWindow, offset, limit int) (hp, cp jettonPageKeys, hotErr, coldErr error) {
	next := func(rows pgx.Rows, k *jettonEventKey) (bool, error) {
		if !rows.Next() {
			return false, rows.Err()
		}
		return true, rows.Scan(&k.now, &k.lt, &k.hash, &k.height)
	}
	var h, c jettonEventKey
	hasHot, hotErr := next(hot, &h)
	hasCold, coldErr := next(cold, &c)
	for i := 0; i < offset+limit && (hasHot || hasCold) && hotErr == nil && coldErr == nil; i++ {
		order := h.compare(c, w)
		takeHot := hasHot && (!hasCold || order <= 0)
		takeCold := hasCold && (!hasHot || order >= 0)
		if i >= offset {
			if takeHot {
				hp.add(h, i-offset)
			} else {
				cp.add(c, i-offset)
			}
		}
		if takeHot {
			hasHot, hotErr = next(hot, &h)
		}
		if takeCold {
			hasCold, coldErr = next(cold, &c)
		}
	}
	return
}

func mixedJettonPage[T any](fc *fedConns, w routeWindow, parts txLtListParts, offset, limit int,
	settings models.RequestSettings, hotPrefix []T, fetch func(*pgxpool.Conn, string, ...any) ([]T, error),
) ([]T, error) {
	coldOnly := func() ([]T, error) {
		return fetch(fc.coldConn, buildTxLtListOffset(parts, offset, limit))
	}
	keys := parts
	keys.clmnQuery = "T.tx_now, T.tx_lt, T.tx_hash, T.mc_seqno"
	query := buildTxLtListOffset(keys, 0, offset+limit)
	if settings.DebugRequest {
		log.Println("Debug query:", query)
	}
	ctx, cancel := requestContext(settings)
	defer cancel()
	hot, err := fc.hotConn.Query(ctx, query)
	if err != nil {
		return coldOnly()
	}
	cold, err := fc.coldConn.Query(ctx, query)
	if err != nil {
		hot.Close()
		return nil, err
	}
	hp, cp, hotErr, coldErr := mergeJettonKeys(hot, cold, w, offset, limit)
	hot.Close()
	cold.Close()
	if err := cmp.Or(coldErr, cold.Err()); err != nil {
		return nil, err
	}
	if hotErr != nil || hot.Err() != nil {
		return coldOnly()
	}

	// Each source has its own finalized height and snapshot. Read payloads by
	// the full partitioned primary key from the source that supplied the key.
	page := make([]T, len(hp.positions)+len(cp.positions))
	query = `select ` + parts.clmnQuery + ` from ` + parts.fromQuery + `
		join unnest($1::tonhash[], $2::bigint[], $3::integer[]) with ordinality as p(hash, lt, height, ord)
			on (T.tx_hash, T.tx_lt, T.mc_seqno) = (p.hash, p.lt, p.height)
		where T.mc_seqno = any($3::integer[]) and T.mc_seqno <= ` + rowdata.FinalizedMC + ` order by p.ord`
	load := func(conn *pgxpool.Conn, p jettonPageKeys) error {
		if len(p.positions) == 0 {
			return nil
		}
		rows, err := fetch(conn, query, p.hashes, p.lts, p.heights)
		if err != nil {
			return err
		}
		if len(rows) != len(p.positions) {
			return fmt.Errorf("expected %d jetton events, got %d", len(p.positions), len(rows))
		}
		for i, pos := range p.positions {
			page[pos] = rows[i]
		}
		return nil
	}
	if len(hotPrefix) >= len(hp.positions) {
		// At offset zero the hot probe already returned this prefix. Duplicates
		// always choose hot, and both reads share a snapshot.
		for i, pos := range hp.positions {
			page[pos] = hotPrefix[i]
		}
	} else if err := load(fc.hotConn, hp); err != nil {
		return coldOnly()
	}
	if err := load(fc.coldConn, cp); err != nil {
		return nil, err
	}
	return page, nil
}
