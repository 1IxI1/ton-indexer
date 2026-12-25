package crud

import (
	"github.com/jackc/pgx/v5/pgxpool"
)

// routeDecision says where to run the unchanged page query.
type routeDecision int

const (
	routeCold      routeDecision = iota // run on cold, done
	routeHot                            // run on hot, done (window entirely in hot)
	routeHotVerify                      // run on hot, verify page, rerun on cold on failure
)

// routeWindow is the request window on the active sort axis only.
type routeWindow struct {
	startLt, endLt       *uint64 // bounds on lt axis (from request LtParams)
	startUtime, endUtime *uint64 // bounds on utime axis (from request UtimeParams)
	orderByNow           bool    // sort axis is utime, not lt
	sortDesc             bool    // resolved sort order
}

// Utime hot checks add a margin to the published boundary. Single-source
// lookups and page verification must use the same floor.
func (w routeWindow) bounds(s hotColdSplit, utimeMarginSec uint64) (start, end *uint64, coldFloor, hotFloor uint64) {
	if w.orderByNow {
		return w.startUtime, w.endUtime, s.Utime, s.Utime + utimeMarginSec
	}
	return w.startLt, w.endLt, s.Lt, s.Lt
}

// classifyRoute picks cold, hot, or hot-with-verification for a paged request.
func classifyRoute(w routeWindow, s hotColdSplit, utimeMarginSec uint64) routeDecision {
	start, end, coldFloor, hotFloor := w.bounds(s, utimeMarginSec)
	// 1. Window entirely below the floor.
	if end != nil && *end < coldFloor {
		return routeCold
	}
	// 2. Lower bound below the floor: the requested window reaches cold.
	if start != nil && *start < hotFloor {
		return routeCold
	}
	// 3. Ascending with no lower bound: first page is the oldest history.
	if !w.sortDesc && start == nil {
		return routeCold
	}
	// 4. Lower bound at or above the floor: whole window is in hot, a short
	//    page is a legitimate full answer.
	if start != nil && *start >= hotFloor {
		return routeHot
	}
	// 5. Descending, no lower bound: hot likely has the page; verify, rerun on
	//    cold if it crossed the floor.
	return routeHotVerify
}

// verifyHotPage accepts a hot page only when it is full, has no NULL sort keys,
// and does not cross below the split floor.
func verifyHotPage(orderKeys []*uint64, limit int, floor uint64) bool {
	if len(orderKeys) < limit {
		return false // short page: hot ran dry below the floor
	}
	for _, k := range orderKeys {
		if k == nil {
			return false // NULL sort key: position vs floor unknown
		}
		if *k < floor {
			return false // page crosses below the split floor
		}
	}
	return true
}

// resolveRouted records the chosen path before a possible cold read.
func resolveRouted(dec routeDecision, hotErr error, verified bool) (useCold, rerun bool) {
	switch dec {
	case routeCold:
		return true, false
	case routeHot:
		if hotErr != nil {
			return true, true
		}
		return false, false
	case routeHotVerify:
		if hotErr != nil || !verified {
			return true, true
		}
		return false, false
	default:
		return true, false
	}
}

// routedPage selects a single source. A retry uses the archive's own frontier;
// callers combining histories must merge prefixes before applying OFFSET.
func routedPage[T any](fc *fedConns, dec routeDecision,
	fetch func(conn *pgxpool.Conn) ([]T, error),
	orderKeyOf func(*T) *uint64, limit int, floor uint64) ([]T, bool, error) {

	if dec == routeCold {
		conn, err := fc.cold()
		if err != nil {
			return nil, false, err
		}
		rows, err := fetch(conn)
		return rows, true, err
	}

	// routeHot / routeHotVerify: attempt hot first.
	var rows []T
	hotConn, hotErr := fc.hot()
	if hotErr == nil {
		rows, hotErr = fetch(hotConn)
	}

	verified := true
	if dec == routeHotVerify && hotErr == nil {
		keys := make([]*uint64, len(rows))
		for i := range rows {
			keys[i] = orderKeyOf(&rows[i])
		}
		verified = verifyHotPage(keys, limit, floor)
	}

	if useCold, _ := resolveRouted(dec, hotErr, verified); !useCold {
		return rows, false, nil
	}

	coldConn, err := fc.cold()
	if err != nil {
		return nil, false, err
	}
	rows, err = fetch(coldConn)
	return rows, true, err
}
