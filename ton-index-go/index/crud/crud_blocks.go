package crud

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
	"github.com/toncenter/ton-indexer/ton-index-go/index/rowdata"
)

var blocksSelect = "select " + parse.BlockColumns("blocks") + " from blocks"

// blocksQueryParts holds the shared pieces of a blocks listing query.
type blocksQueryParts struct {
	filterList []string
	orderBy    string
	mcSeqno    *int32
}

func buildBlocksParts(req models.BlocksRequest, sortOrder string) blocksQueryParts {
	utime_req := req.GetUtimeParams()
	lt_req := req.GetLtParams()
	filter_list := []string{"mc_block_seqno <= " + rowdata.FinalizedMC}

	if v := req.Workchain; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("workchain = %d", *v))
	}
	if v := req.Shard; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("shard = %d", *v))
	}
	if v := req.Seqno; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("seqno = %d", *v))
	}
	if v := req.RootHash; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("root_hash = '%s'", v.FilterString()))
	}
	if v := req.FileHash; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("file_hash = '%s'", v.FilterString()))
	}
	// A masterchain block's own seqno also identifies its history partition.
	mcSeqno := req.McSeqno
	if mcSeqno == nil && req.Workchain != nil && *req.Workchain == -1 {
		mcSeqno = req.Seqno
	}
	if mcSeqno != nil {
		filter_list = append(filter_list, fmt.Sprintf("mc_block_seqno = %d", *mcSeqno))
	}
	if v := utime_req.StartUtime; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("gen_utime >= %d", *v))
	}
	if v := utime_req.EndUtime; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("gen_utime <= %d", *v))
	}
	if v := lt_req.StartLt; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("start_lt >= %d", *v))
	}
	if v := lt_req.EndLt; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("start_lt <= %d", *v))
	}

	orderBy := ""
	if sortOrder != "" {
		orderBy = fmt.Sprintf(" order by gen_utime %s, -workchain %s, shard %s, seqno %s",
			sortOrder, sortOrder, sortOrder, sortOrder)
	}
	return blocksQueryParts{filterList: filter_list, orderBy: orderBy, mcSeqno: mcSeqno}
}

func buildBlocksOffsetQuery(p blocksQueryParts, offset, limit int) string {
	filter_query := ``
	if len(p.filterList) > 0 {
		filter_query = ` where ` + strings.Join(p.filterList, " and ")
	}
	limit_query := fmt.Sprintf(" limit %d offset %d", max(1, limit), max(0, offset))
	return blocksSelect + filter_query + p.orderBy + limit_query
}

func queryBlocksImpl(query string, conn SQLQueryer, settings models.RequestSettings, args ...any) ([]models.Block, error) {
	ctx, cancel := context.WithTimeout(context.Background(), settings.Timeout)
	defer cancel()
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer rows.Close()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("query timeout %v", settings.Timeout)
	}

	blks := []models.Block{}
	for rows.Next() {
		// BlockColumns starts with workchain (NOT NULL). A NULL marks a
		// shard_state reference without a matching block in the LEFT JOIN.
		if rows.RawValues()[0] == nil {
			return nil, models.IndexError{Code: 503, Message: "incomplete shard state: referenced block is missing"}
		}
		blk, err := parse.ScanBlock(rows)
		if err != nil {
			return nil, models.IndexError{Code: 500, Message: err.Error()}
		}
		blks = append(blks, *blk)
	}
	if err := rows.Err(); err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	return blks, nil
}

func queryBlockExists(seqno int32, conn *pgxpool.Conn, settings models.RequestSettings) (bool, error) {
	ctx, cancel_ctx := context.WithTimeout(context.Background(), settings.Timeout)
	defer cancel_ctx()
	query := `select exists (
		select 1 from blocks
		where workchain = -1
		  and shard = -9223372036854775808
		  and seqno = $1 and mc_block_seqno = $1
		  and mc_block_seqno <= ` + rowdata.FinalizedMC + `
	)`
	var exists bool
	if err := conn.QueryRow(ctx, query, seqno).Scan(&exists); err != nil {
		return false, models.IndexError{Code: 500, Message: err.Error()}
	}
	return exists, nil
}

// Block ranges route by gen_utime only; start_lt/end_lt stay plain block filters.
func blocksRouteWindow(req models.BlocksRequest, sortOrder string) routeWindow {
	utime_req := req.GetUtimeParams()
	return routeWindow{
		startUtime: (*uint64)(utime_req.StartUtime),
		endUtime:   (*uint64)(utime_req.EndUtime),
		orderByNow: true,
		sortDesc:   sortOrder == "desc",
	}
}

// blocksOrderKey returns gen_utime, the only blocks router axis.
func blocksOrderKey(b *models.Block) *uint64 {
	v := uint64(b.GenUtime)
	return &v
}

// queryBlocksRouted fetches one page via the hot/cold router.
func queryBlocksRouted(
	fc *fedConns,
	req models.BlocksRequest,
	parts blocksQueryParts,
	sortOrder string,
	offset, limit int,
	fetch func(query string, conn *pgxpool.Conn) ([]models.Block, error),
) ([]models.Block, error) {
	query := buildBlocksOffsetQuery(parts, offset, limit)

	// Single pool: read cold directly, no classification.
	dec := routeCold
	var floor uint64
	if fc.federated {
		w := blocksRouteWindow(req, sortOrder)
		dec = classifyRoute(w, fc.split, fc.utimeMargin)

		// Blocks verify against the utime floor.
		floor = fc.split.Utime + fc.utimeMargin
	}

	res, _, err := routedPage(fc, dec,
		func(conn *pgxpool.Conn) ([]models.Block, error) { return fetch(query, conn) },
		blocksOrderKey, limit, floor)
	return res, err
}

var (
	masterchainSelect      = blocksSelect + " where workchain = -1 and seqno = mc_block_seqno"
	firstMasterchainQuery  = masterchainSelect + " and mc_block_seqno <= " + rowdata.FinalizedMC + " order by seqno asc limit 1"
	lastMasterchainQuery   = masterchainSelect + " and mc_block_seqno = " + rowdata.FinalizedMC + " order by seqno desc limit 1"
	masterchainBoundsQuery = "(" + firstMasterchainQuery + ") union all (" + lastMasterchainQuery + ") order by seqno"
	errNoFinalizedBlock    = models.IndexError{Code: 404, Message: "no finalized masterchain block"}
)

func queryMasterchainBounds(conn SQLQueryer, settings models.RequestSettings) (*models.MasterchainInfo, error) {
	blocks, err := queryBlocksImpl(masterchainBoundsQuery, conn, settings)
	if err != nil {
		return nil, err
	}
	// UNION ALL returns both endpoints even when they are the same block.
	// A lone first block means the exact finalized height is missing.
	if len(blocks) != 2 {
		return nil, errNoFinalizedBlock
	}
	return &models.MasterchainInfo{First: &blocks[0], Last: &blocks[1]}, nil
}

func (db *DbClient) QueryMasterchainInfo(settings models.RequestSettings) (*models.MasterchainInfo, error) {
	if db.HotPool == nil {
		return queryMasterchainBounds(db.Pool, settings)
	}

	fc, release, err := db.historySnapshot(settings)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer release()

	ctx, cancel_ctx := context.WithTimeout(context.Background(), settings.Timeout)
	defer cancel_ctx()

	// Hot and cold publish independent finalized heights.
	hotConn, err := fc.hot()
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	last, err := parse.ScanBlock(hotConn.QueryRow(ctx, lastMasterchainQuery))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNoFinalizedBlock
	}
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	coldConn, err := fc.cold()
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	first, err := parse.ScanBlock(coldConn.QueryRow(ctx, firstMasterchainQuery))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNoFinalizedBlock
	}
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	info := models.MasterchainInfo{Last: last, First: first}
	return &info, nil
}

func (db *DbClient) QueryBlocks(
	req models.BlocksRequest,
	settings models.RequestSettings,
) ([]models.Block, error) {
	lim_req := req.GetLimitParams()
	sortOrder := "" // "" => no ORDER BY (preserves the original arbitrary order for unsorted listings)
	if v := lim_req.Sort; v != nil {
		var serr error
		sortOrder, serr = getSortOrder(*v)
		if serr != nil {
			return nil, serr
		}
	}
	offset := 0
	if lim_req.Offset != nil {
		offset = int(max(0, *lim_req.Offset))
	}
	limit := int32(settings.DefaultLimit)
	if lim_req.Limit != nil {
		limit = max(1, *lim_req.Limit)
		if limit > int32(settings.MaxLimit) {
			return nil, models.IndexError{Code: 422, Message: fmt.Sprintf("limit is not allowed: %d > %d", limit, settings.MaxLimit)}
		}
	}

	fc, release, err := db.acquireFedForRequest(settings)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer release()

	// Use the same page order for a masterchain round in every layout.
	effSort := sortOrder
	if effSort == "" && (fc.federated || req.McSeqno != nil) {
		effSort = "desc"
	}
	parts := buildBlocksParts(req, effSort)
	fetch := func(query string, conn *pgxpool.Conn) ([]models.Block, error) {
		if settings.DebugRequest {
			log.Println("Debug query:", query)
		}
		return queryBlocksImpl(query, conn, settings)
	}

	// A specific masterchain round lives wholly in one partition.
	if parts.mcSeqno != nil {
		conn, cerr := fc.connForSeqno(uint64(*parts.mcSeqno))
		if cerr != nil {
			return nil, models.IndexError{Code: 500, Message: cerr.Error()}
		}
		return fetch(buildBlocksOffsetQuery(parts, offset, int(limit)), conn)
	}

	return queryBlocksRouted(fc, req, parts, effSort, offset, int(limit), fetch)
}

// An unchanged tip may precede the first retained round. Keep unmatched
// references visible so a partial state cannot look like a complete one.
var shardStateQuery = `select ` + parse.BlockColumns("B") + ` from shard_state as S left join blocks as B
		on S.workchain = B.workchain and S.shard = B.shard and S.seqno = B.seqno
		and B.mc_block_seqno <= $1
		where S.mc_seqno = $1 and S.mc_seqno <= ` + rowdata.FinalizedMC + `
		order by S.mc_seqno, S.workchain, S.shard, S.seqno`

func (db *DbClient) QueryShards(
	req models.ShardsRequest,
	settings models.RequestSettings,
) ([]models.Block, error) {
	fc, release, err := db.acquireFedForRequest(settings)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer release()
	conn, err := fc.connForSeqno(uint64(req.Seqno))
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	return queryBlocksImpl(shardStateQuery, conn, settings, req.Seqno)
}
