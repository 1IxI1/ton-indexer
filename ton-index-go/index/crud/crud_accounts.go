package crud

import (
	"log"
	"strings"

	"github.com/toncenter/ton-indexer/ton-index-go/index/detect"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
	"github.com/toncenter/ton-indexer/ton-index-go/index/rowdata"
)

func buildAccountStatesQuery(req models.AccountRequest, walletOnly, withMethods bool) string {
	var columns string
	from := `latest_account_states A`
	if walletOnly {
		// Wallet parsing needs data even when include_boc is false.
		columns = `A.account, A.balance, A.balance_extra_currencies, A.account_status,
			A.last_trans_hash, A.last_trans_lt, A.code_hash, A.data_boc`
	} else {
		columns = `A.account, A.hash, A.balance, A.balance_extra_currencies, A.account_status,
			A.frozen_hash, A.last_trans_hash, A.last_trans_lt, A.data_hash, A.code_hash`
		if req.IncludeBOC == nil || *req.IncludeBOC {
			columns += `, A.data_boc, B.code_boc`
			from += ` LEFT JOIN account_codes B ON A.code_hash = B.code_hash`
		} else {
			columns += `, NULL, NULL`
		}
	}
	if withMethods {
		columns += `, C.methods`
		from += ` LEFT JOIN contract_methods C ON A.code_hash = C.code_hash`
	}
	query := `SELECT ` + columns + ` FROM ` + from
	var filters []string
	if f := filterByArray("A.account", req.AccountAddress); f != "" {
		filters = append(filters, f)
	}
	if f := filterByArray("A.code_hash", req.CodeHash); f != "" {
		filters = append(filters, f)
	}
	if len(filters) > 0 {
		query += " WHERE " + strings.Join(filters, " AND ")
	}
	if len(req.AccountAddress) > 1 {
		query += " ORDER BY A.account"
	}
	return query + " LIMIT 1000"
}

func readAccountStates(req models.AccountRequest, conn SQLQueryer, settings models.RequestSettings, walletOnly bool) ([]models.AccountStateFull, error) {
	withMethods := !walletOnly || !settings.NoAddressBook
	query := buildAccountStatesQuery(req, walletOnly, withMethods)
	if settings.DebugRequest {
		log.Println("Debug query:", query)
	}
	ctx, cancel := requestContext(settings)
	defer cancel()
	rows, err := conn.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := []models.AccountStateFull{}
	for rows.Next() {
		var state *models.AccountStateFull
		if walletOnly {
			state, err = parse.ScanWalletAccount(rows, withMethods)
		} else {
			state, err = parse.ScanAccountStateFull(rows)
		}
		if err != nil {
			return nil, err
		}
		states = append(states, *state)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if withMethods {
		return states, detect.MarkAccountStates(states)
	}
	return states, nil
}

// Keep the domain selection in sync with QueryAddressBookImpl. The account
// rows and their interfaces are already available from the same snapshot.
func fillAccountDomains(conn SQLQueryer, addresses []models.AccountAddress, book models.AddressBook, settings models.RequestSettings) error {
	query := `SELECT DISTINCT ON (d.nft_item_owner) d.nft_item_owner, d.domain
		FROM dns_entries d
		WHERE d.nft_item_owner = ANY($1::tonaddr[])
		  AND d.nft_item_owner::text = d.dns_wallet::text`
	if settings.DnsSelfAssignedOnly {
		query += ` AND ` + dnsWriterIsOwner
	}
	query += ` ORDER BY d.nft_item_owner, length(d.domain), d.domain`
	ctx, cancel := requestContext(settings)
	defer cancel()
	rows, err := conn.Query(ctx, query, tonaddrArrayParam(addresses))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var account models.AccountAddress
		var domain *string
		if err := rows.Scan(&account, &domain); err != nil {
			return err
		}
		entry := book[account]
		entry.Domain = domain
		book[account] = entry
	}
	return rows.Err()
}

func enrichAccountStates(conn SQLQueryer, states []models.AccountStateFull, settings models.RequestSettings) (models.AddressBook, models.Metadata, error) {
	if len(states) == 0 || (settings.NoAddressBook && settings.NoMetadata) {
		return models.AddressBook{}, models.Metadata{}, nil
	}
	bookSize := 0
	if !settings.NoAddressBook {
		bookSize = len(states)
	}
	book := make(models.AddressBook, bookSize)
	// Account and both joined code hashes are primary keys, so each address
	// occurs at most once even when the request contained duplicates.
	addresses := make([]models.AccountAddress, 0, len(states))
	for i := range states {
		state := &states[i]
		if state.AccountAddress == nil || state.AccountAddress.IsAddressNone() {
			continue
		}
		account := *state.AccountAddress
		addresses = append(addresses, account)
		if !settings.NoAddressBook {
			friendly := models.GetAccountAddressFriendly(account, state.CodeHash, settings.IsTestnet)
			interfaces := state.Interfaces
			if state.CodeHash == nil {
				// Known accounts without code have null interfaces in the book.
				interfaces = new([]string)
			}
			book[account] = models.AddressBookRow{UserFriendly: &friendly, Interfaces: interfaces}
		}
	}
	if len(book) > 0 {
		if err := fillAccountDomains(conn, addresses, book, settings); err != nil {
			return nil, nil, models.IndexError{Code: 500, Message: err.Error()}
		}
	}
	if len(addresses) > 0 && !settings.NoMetadata {
		metadata, err := QueryMetadataImpl(addresses, conn, settings)
		return book, metadata, err
	}
	return book, models.Metadata{}, nil
}

func queryTopAccountBalancesImpl(query string, conn SQLQueryer, settings models.RequestSettings) ([]models.AccountBalance, error) {
	ctx, cancel := requestContext(settings)
	defer cancel()
	rows, err := conn.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	balances := []models.AccountBalance{}
	for rows.Next() {
		balance, err := parse.ScanAccountBalance(rows)
		if err != nil {
			return nil, err
		}
		balances = append(balances, *balance)
	}
	return balances, rows.Err()
}

func (db *DbClient) QueryAccountStates(req models.AccountRequest, settings models.RequestSettings) ([]models.AccountStateFull, models.AddressBook, models.Metadata, error) {
	return db.queryAccountStates(req, settings, false)
}

func (db *DbClient) queryAccountStates(
	account_req models.AccountRequest,
	settings models.RequestSettings,
	walletOnly bool,
) ([]models.AccountStateFull, models.AddressBook, models.Metadata, error) {
	conn, releaseConn, err := db.stateSnapshot(settings)
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer releaseConn()

	res, err := readAccountStates(account_req, conn, settings, walletOnly)
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	book, metadata, err := enrichAccountStates(conn, res, settings)
	return res, book, metadata, err
}

func (db *DbClient) QueryWalletStates(
	account_req models.AccountRequest,
	settings models.RequestSettings,
) ([]models.WalletState, models.AddressBook, models.Metadata, error) {
	states, book, metadata, err := db.queryAccountStates(account_req, settings, true)
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	res := make([]models.WalletState, 0, len(states))
	for _, state := range states {
		loc, err := parse.ParseWalletState(state)
		if err != nil {
			return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
		}
		res = append(res, *loc)
	}
	return res, book, metadata, nil
}

// Publications are retained on hot even after the corresponding messages
// have aged out. Standalone installations use the same table in the main pool.
func (db *DbClient) FillPQKeysPublished(wallets []models.WalletState, settings models.RequestSettings) error {
	if len(wallets) == 0 {
		return nil
	}
	pool := db.HotPool
	if pool == nil {
		pool = db.Pool
	}
	ctx, cancel := requestContext(settings)
	defer cancel()
	addresses := make([]string, len(wallets))
	for i := range wallets {
		addresses[i] = string(wallets[i].AccountAddress)
		wallets[i].PQKeysPublished = false
	}
	// Return only matching positions. EXISTS stops at the first publication
	// even if a wallet has published many times.
	rows, err := pool.Query(ctx, `SELECT a.pos - 1 FROM unnest($1::tonaddr[]) WITH ORDINALITY AS a(wallet, pos)
		WHERE EXISTS (SELECT 1 FROM pq_key_publications p WHERE p.wallet = a.wallet AND p.mc_seqno <= `+rowdata.FinalizedMC+`)`, addresses)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		if err := rows.Scan(&i); err != nil {
			return err
		}
		wallets[i].PQKeysPublished = true
	}
	return rows.Err()
}

func (db *DbClient) QueryTopAccountBalances(req models.TopAccountsByBalanceRequest, settings models.RequestSettings) ([]models.AccountBalance, error) {
	lim_req := req.GetLimitParams()
	limit_query, err := limitQuery(lim_req, settings)
	if err != nil {
		return nil, err
	}
	query := `select account, balance from latest_account_states order by balance desc, account` + limit_query

	// read data
	conn, releaseConn, err := db.stateSnapshot(settings)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer releaseConn()

	res, err := queryTopAccountBalancesImpl(query, conn, settings)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	return res, nil
}
