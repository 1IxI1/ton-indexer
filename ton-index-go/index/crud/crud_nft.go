package crud

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/detect"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
	"github.com/toncenter/ton-indexer/ton-index-go/index/rowdata"
)

func buildNFTCollectionsQuery(req models.NFTCollectionRequest, settings models.RequestSettings) (string, error) {
	lim_req := req.GetLimitParams()
	clmn_query := ` N.address, N.next_item_index, N.owner_address, N.collection_content, 
				    N.data_hash, N.code_hash, N.last_transaction_lt`
	from_query := ` nft_collections as N`
	var filter_list []string
	filter_query := ``
	orderby_query := ` order by id asc`
	limit_query, err := limitQuery(lim_req, settings)
	if err != nil {
		return "", err
	}

	if v := req.CollectionAddress; v != nil {
		filter_str := filterByArray("N.address", v)
		if len(filter_str) > 0 {
			filter_list = append(filter_list, filter_str)
		}
	}
	if v := req.OwnerAddress; v != nil {
		filter_str := filterByArray("N.owner_address", v)
		if len(filter_str) > 0 {
			filter_list = append(filter_list, filter_str)
		}
	}

	// build query
	if len(filter_list) > 0 {
		filter_query = ` where ` + strings.Join(filter_list, " and ")
	}
	query := `select` + clmn_query
	query += ` from ` + from_query
	query += filter_query
	query += orderby_query
	query += limit_query
	return query, nil
}

const nftItemWithCollectionColumns = `
	N.address, N.init, N.index, N.collection_address, N.owner_address, N.content,
	N.last_transaction_lt, N.code_hash, N.data_hash,
	C.address, C.next_item_index, C.owner_address, C.collection_content,
	C.data_hash, C.code_hash, C.last_transaction_lt,
	current_sale.address, current_sale.nft_owner_address,
	current_auction.address, current_auction.nft_owner, T.address`

// Resolve the listing from the current item even when /nft/sales was asked
// for a previous sale of the same NFT. Match the GetGems joins for real_owner.
const nftGetgemsJoins = `
	LEFT JOIN getgems_nft_sales current_sale
		ON current_sale.address = N.owner_address AND current_sale.nft_address = N.address
	LEFT JOIN getgems_nft_auctions current_auction
		ON current_auction.address = N.owner_address AND current_auction.nft_addr = N.address`

const activeTelemint = `T.end_time > extract(epoch from now())`
const nftTelemintJoin = `
	LEFT JOIN telemint_nft_items T ON T.address = N.address AND ` + activeTelemint

func buildNFTItemsQuery(req models.NFTItemRequest, settings models.RequestSettings) (string, []any, error) {
	lim_req := req.GetLimitParams()
	args := []any{}
	var filter_list []string
	filter_query := ``
	orderby_query := ` order by N.id asc`
	limit_query, err := limitQuery(lim_req, settings)
	if err != nil {
		return "", nil, err
	}

	if v := req.Address; v != nil {
		filter_str := filterByArray("N.address", v)
		if len(filter_str) > 0 {
			filter_list = append(filter_list, filter_str)
		}
	}
	if v := req.OwnerAddress; v != nil {
		var filter_str string
		if req.IncludeOnSale != nil && *req.IncludeOnSale {
			filter_str = filterByArray("N.real_owner", v)
		} else {
			filter_str = filterByArray("N.owner_address", v)
		}
		if len(filter_str) > 0 {
			filter_list = append(filter_list, filter_str)
		}
		orderby_query = ` order by N.owner_address, N.collection_address, N.index, N.id`
	}
	if v := req.CollectionAddress; v != nil {
		if len(req.CollectionAddress) == 1 {
			filter_list = append(filter_list, fmt.Sprintf("N.collection_address = '%s'", v[0].FilterString()))
			orderby_query = ` order by N.collection_address, N.index, N.id`
		} else if len(req.CollectionAddress) > 1 {
			filter_str := filterByArray("N.collection_address", v)
			if len(filter_str) > 0 {
				filter_list = append(filter_list, filter_str)
			}
		}
	}
	if v := req.Index; len(v) > 0 {
		if req.CollectionAddress == nil {
			return ``, nil, models.IndexError{Code: 422, Message: "index parameter is not allowed without the collection_address"}
		}
		filtered := v[:0]
		for _, s := range v {
			if s != "" {
				filtered = append(filtered, s)
			}
		}
		if len(filtered) > 0 {
			args = append(args, filtered)
			filter_list = append(filter_list, fmt.Sprintf("N.index = ANY($%d)", len(args)))
		}
	}
	if v := req.SortByLastTransactionLt; v != nil && *v {
		orderby_query = ` order by N.last_transaction_lt desc, N.id`
	}

	// build query
	if len(filter_list) > 0 {
		filter_query = ` where ` + strings.Join(filter_list, " and ")
	}
	// Choose one row per collection only within the requested page. The window
	// may reorder rows, so restore the full page order after the joins.
	query := `WITH page AS (
		SELECT N.* FROM nft_items N` + filter_query + orderby_query + limit_query + `
	)
	SELECT ` + nftItemWithCollectionColumns + `
	FROM (
		SELECT page.*, CASE WHEN row_number() OVER (PARTITION BY collection_address) = 1
			THEN collection_address END AS collection_key
		FROM page
	) N
	LEFT JOIN nft_collections C ON C.address = N.collection_key` + nftGetgemsJoins + nftTelemintJoin + orderby_query
	return query, args, nil
}

const nftTransfersColumns = ` T.tx_hash, T.tx_lt, T.tx_now, T.tx_aborted, T.query_id,
	T.nft_item_address, T.nft_item_index, coalesce(T.nft_collection_address::text, '') as nft_collection_address, coalesce(T.old_owner::text, '') as old_owner, coalesce(T.new_owner::text, '') as new_owner, T.response_destination, T.custom_payload,
	T.forward_amount, T.forward_payload, T.trace_id`

// nftTransfersParts holds the shared pieces of an NFT transfers listing query.
type nftTransfersParts struct {
	fromQuery  string
	filterList []string
	orderBy    string
	orderByNow bool
}

func nftTransfersQueryParts(req models.NFTTransferRequest, sortOrder string) nftTransfersParts {
	utime_req := req.GetUtimeParams()
	lt_req := req.GetLtParams()

	from_query := ` nft_transfers as T`
	filter_list := []string{"T.mc_seqno <= " + rowdata.FinalizedMC}

	if v := req.OwnerAddress; v != nil {
		if v1 := req.Direction; v1 != nil {
			f_str := ``
			if *v1 == "in" {
				f_str = filterByArray("T.new_owner", v)
			} else {
				f_str = filterByArray("T.old_owner", v)
			}
			if len(f_str) > 0 {
				filter_list = append(filter_list, f_str)
			}
		} else {
			f1_str := filterByArray("T.old_owner", v)
			f2_str := filterByArray("T.new_owner", v)
			if len(f1_str) > 0 {
				filter_list = append(filter_list, fmt.Sprintf("(%s or %s)", f1_str, f2_str))
			}
		}
	}
	if v := req.ItemAddress; v != nil {
		filter_str := filterByArray("T.nft_item_address", v)
		if len(filter_str) > 0 {
			filter_list = append(filter_list, filter_str)
		}
	}
	if v := req.CollectionAddress; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("T.nft_collection_address = '%s'", v.FilterString()))
	}

	orderByNow := false
	if v := utime_req.StartUtime; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("T.tx_now >= %d", *v))
		orderByNow = true
	}
	if v := utime_req.EndUtime; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("T.tx_now <= %d", *v))
		orderByNow = true
	}
	if v := lt_req.StartLt; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("T.tx_lt >= %d", *v))
	}
	if v := lt_req.EndLt; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("T.tx_lt <= %d", *v))
	}

	order_col := "T.tx_lt"
	if orderByNow {
		order_col = "T.tx_now"
	}
	orderby_query := fmt.Sprintf(" order by %s %s", order_col, sortOrder)

	return nftTransfersParts{fromQuery: from_query, filterList: filter_list, orderBy: orderby_query, orderByNow: orderByNow}
}

func buildNFTTransfersOffsetQuery(p nftTransfersParts, offset, limit int) string {
	filter_query := ``
	if len(p.filterList) > 0 {
		filter_query = ` where ` + strings.Join(p.filterList, " and ")
	}
	limit_query := fmt.Sprintf(" limit %d offset %d", max(1, limit), max(0, offset))
	return `select` + nftTransfersColumns + ` from` + p.fromQuery + filter_query + p.orderBy + limit_query
}

func queryNFTCollectionsImpl(query string, conn SQLQueryer, settings models.RequestSettings) ([]models.NFTCollection, error) {
	ctx, cancel_ctx := context.WithTimeout(context.Background(), settings.Timeout)
	defer cancel_ctx()
	rows, err := conn.Query(ctx, query)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer rows.Close()

	nfts := []models.NFTCollection{}
	for rows.Next() {
		if nft, err := parse.ScanNFTCollection(rows); err == nil {
			nfts = append(nfts, *nft)
		} else {
			return nil, models.IndexError{Code: 500, Message: err.Error()}
		}
	}
	if rows.Err() != nil {
		return nil, models.IndexError{Code: 500, Message: rows.Err().Error()}
	}

	return nfts, nil
}

func queryNFTItemsWithCollectionsImpl(query string, conn SQLQueryer, settings models.RequestSettings, args ...any) ([]models.NFTItem, error) {
	ctx, cancel_ctx := context.WithTimeout(context.Background(), settings.Timeout)
	defer cancel_ctx()
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer rows.Close()

	nfts := []models.NFTItem{}
	for rows.Next() {
		if nft, err := parse.ScanNFTItemWithCollection(rows); err == nil {
			nfts = append(nfts, *nft)
		} else {
			return nil, models.IndexError{Code: 500, Message: err.Error()}
		}
	}
	if rows.Err() != nil {
		return nil, models.IndexError{Code: 500, Message: rows.Err().Error()}
	}
	shareNFTCollections(nfts)
	return nfts, nil
}

// Any item on the page can carry the collection, including the last one.
func shareNFTCollections(items []models.NFTItem) {
	collections := make(map[models.AccountAddress]*models.NFTCollection)
	for i := range items {
		if c := items[i].Collection; c != nil {
			collections[c.Address] = c
		}
	}
	for i := range items {
		if addr := items[i].CollectionAddress; addr != nil {
			items[i].Collection = collections[*addr]
		}
	}
}

func queryNFTTransfersImpl(query string, conn *pgxpool.Conn, settings models.RequestSettings) ([]models.NFTTransfer, error) {
	ctx, cancel_ctx := context.WithTimeout(context.Background(), settings.Timeout)
	defer cancel_ctx()
	rows, err := conn.Query(ctx, query)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer rows.Close()

	res := []models.NFTTransfer{}
	for rows.Next() {
		if loc, err := parse.ScanNFTTransfer(rows); err == nil {
			res = append(res, *loc)
		} else {
			return nil, models.IndexError{Code: 500, Message: err.Error()}
		}
	}
	if rows.Err() != nil {
		return nil, models.IndexError{Code: 500, Message: rows.Err().Error()}
	}
	return res, nil
}

// nftTransferOrderKey returns the row's non-null router sort key.
func nftTransferOrderKey(orderByNow bool) func(*models.NFTTransfer) *uint64 {
	if orderByNow {
		return func(t *models.NFTTransfer) *uint64 {
			v := uint64(t.TransactionNow)
			return &v
		}
	}
	return func(t *models.NFTTransfer) *uint64 {
		v := uint64(t.TransactionLt)
		return &v
	}
}

// queryNFTTransfersRouted fetches one page via the hot/cold router.
func queryNFTTransfersRouted(
	fc *fedConns,
	req models.NFTTransferRequest,
	parts nftTransfersParts,
	sortOrder string,
	offset, limit int,
	fetch func(query string, conn *pgxpool.Conn) ([]models.NFTTransfer, error),
) ([]models.NFTTransfer, error) {
	query := buildNFTTransfersOffsetQuery(parts, offset, limit)

	// Single pool: read cold directly, no classification.
	dec := routeCold
	var floor uint64
	if fc.federated {
		w := routeWindow{
			startLt:    req.StartLt,
			endLt:      req.EndLt,
			startUtime: (*uint64)(req.StartUtime),
			endUtime:   (*uint64)(req.EndUtime),
			orderByNow: parts.orderByNow,
			sortDesc:   sortOrder == "desc",
		}
		dec = classifyRoute(w, fc.split, fc.utimeMargin)

		// Verify against the same floor classifyRoute used.
		floor = fc.split.Lt
		if parts.orderByNow {
			floor = fc.split.Utime + fc.utimeMargin
		}
	}

	res, _, err := routedPage(fc, dec,
		func(conn *pgxpool.Conn) ([]models.NFTTransfer, error) { return fetch(query, conn) },
		nftTransferOrderKey(parts.orderByNow), limit, floor)
	return res, err
}

func (db *DbClient) QueryNFTCollections(
	nft_req models.NFTCollectionRequest,
	settings models.RequestSettings,
) ([]models.NFTCollection, models.AddressBook, models.Metadata, error) {
	query, err := buildNFTCollectionsQuery(nft_req, settings)
	if settings.DebugRequest {
		log.Println("Debug query:", query)
	}
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	// read data
	conn, releaseConn, err := db.stateSnapshot(settings)
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer releaseConn()

	res, err := queryNFTCollectionsImpl(query, conn, settings)
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	addr_list := []models.AccountAddress{}
	for _, t := range res {
		addr_list = append(addr_list, t.Address)
		if t.OwnerAddress != nil {
			addr_list = append(addr_list, *t.OwnerAddress)
		}
	}
	book, metadata, err := enrichState(conn, uniqueAccountAddresses(addr_list), settings)
	return res, book, metadata, err
}

func appendNFTItemAddresses(addresses []models.AccountAddress, item *models.NFTItem) []models.AccountAddress {
	addresses = append(addresses, item.Address)
	for _, a := range []*models.AccountAddress{item.CollectionAddress, item.OwnerAddress, item.RealOwner, item.SaleContractAddress, item.AuctionContractAddress} {
		if a != nil {
			addresses = append(addresses, *a)
		}
	}
	return addresses
}

func nftItemAddresses(items []models.NFTItem) []models.AccountAddress {
	var addresses []models.AccountAddress
	for i := range items {
		addresses = appendNFTItemAddresses(addresses, &items[i])
	}
	return uniqueAccountAddresses(addresses)
}

func (db *DbClient) QueryNFTItems(
	nft_req models.NFTItemRequest,
	settings models.RequestSettings,
) ([]models.NFTItem, models.AddressBook, models.Metadata, error) {
	query, args, err := buildNFTItemsQuery(nft_req, settings)
	if settings.DebugRequest {
		log.Println("Debug query:", query)
	}
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	// read data
	conn, releaseConn, err := db.stateSnapshot(settings)
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer releaseConn()

	res, err := queryNFTItemsWithCollectionsImpl(query, conn, settings, args...)
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	book, metadata, err := enrichState(conn, nftItemAddresses(res), settings)
	return res, book, metadata, err
}

func (db *DbClient) QueryNFTTransfers(
	req models.NFTTransferRequest,
	settings models.RequestSettings,
) ([]models.NFTTransfer, models.AddressBook, models.Metadata, error) {
	lim_req := req.GetLimitParams()
	sortOrder := "desc"
	if v := lim_req.Sort; v != nil {
		var serr error
		sortOrder, serr = getSortOrder(*v)
		if serr != nil {
			return nil, nil, nil, serr
		}
	}
	limit := int32(settings.DefaultLimit)
	if lim_req.Limit != nil {
		limit = max(1, *lim_req.Limit)
		if limit > int32(settings.MaxLimit) {
			return nil, nil, nil, models.IndexError{Code: 422, Message: fmt.Sprintf("limit is not allowed: %d > %d", limit, settings.MaxLimit)}
		}
	}

	fc, release, err := db.acquireFedForRequest(settings)
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer release()

	parts := nftTransfersQueryParts(req, sortOrder)
	offset := 0
	if lim_req.Offset != nil {
		offset = int(max(0, *lim_req.Offset))
	}

	fetch := func(query string, conn *pgxpool.Conn) ([]models.NFTTransfer, error) {
		if settings.DebugRequest {
			log.Println("Debug query:", query)
		}
		return queryNFTTransfersImpl(query, conn, settings)
	}

	res, err := queryNFTTransfersRouted(fc, req, parts, sortOrder, offset, int(limit), fetch)
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	release()
	if err := detect.MarkNFTTransfers(res); err != nil {
		hashes := make([]string, len(res))
		for i, t := range res {
			hashes[i] = string(t.TransactionHash)
		}
		log.Printf("Error marking nft transfers with hashes %v: %v", hashes, err)
	}
	addr_list := []models.AccountAddress{}
	for _, t := range res {
		addr_list = append(addr_list, t.NftItemAddress)
		addr_list = append(addr_list, t.NftCollectionAddress)
		addr_list = append(addr_list, t.OldOwner)
		addr_list = append(addr_list, t.NewOwner)
		if t.ResponseDestination != nil {
			addr_list = append(addr_list, *t.ResponseDestination)
		}
	}
	book, metadata, err := db.enrichPage(addr_list, settings)
	return res, book, metadata, err
}
