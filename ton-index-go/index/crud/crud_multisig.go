package crud

import (
	"fmt"
	"log"
	"strings"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
)

func buildMultisigQuery(multisig_req models.MultisigRequest, settings models.RequestSettings) (string, error) {
	lim_req := multisig_req.GetLimitParams()

	var conditions []string

	if len(multisig_req.Address) > 0 {
		conditions = append(conditions, filterByArray("m.address", multisig_req.Address))
	}

	if len(multisig_req.WalletAddress) > 0 {
		var walletAddresses []string
		for _, addr := range multisig_req.WalletAddress {
			walletAddresses = append(walletAddresses, fmt.Sprintf("'%s'", addr.FilterString()))
		}

		walletAddressesStr := strings.Join(walletAddresses, ",")
		conditions = append(conditions, fmt.Sprintf("(m.signers && ARRAY[%s]::tonaddr[] OR m.proposers && ARRAY[%s]::tonaddr[])",
			walletAddressesStr, walletAddressesStr))
	}

	var whereClause string
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	sort_order := "desc"
	if lim_req.Sort != nil {
		var err error
		sort_order, err = getSortOrder(*lim_req.Sort)
		if err != nil {
			return "", err
		}
	}

	limit_query, err := limitQuery(lim_req, settings)
	if err != nil {
		return "", err
	}

	query := fmt.Sprintf(`
		SELECT m.address, m.next_order_seqno, m.threshold, m.signers, m.proposers,
		       m.last_transaction_lt, m.code_hash, m.data_hash
		FROM multisig m
		%s
		ORDER BY m.id %s %s`,
		whereClause, sort_order, limit_query)

	return query, nil
}

const multisigOrderColumns = `address, multisig_address, order_seqno, threshold, sent_for_execution, approvals_mask,
	approvals_num, expiration_date, order_boc, signers, last_transaction_lt, code_hash, data_hash`

func buildMultisigOrderQuery(order_req models.MultisigOrderRequest, settings models.RequestSettings) (string, error) {
	lim_req := order_req.GetLimitParams()

	var conditions []string

	if len(order_req.Address) > 0 {
		conditions = append(conditions, filterByArray("address", order_req.Address))
	}

	if len(order_req.MultisigAddress) > 0 {
		conditions = append(conditions, filterByArray("multisig_address", order_req.MultisigAddress))
	}

	var whereClause string
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	sort_order := "desc"
	if lim_req.Sort != nil {
		var err error
		sort_order, err = getSortOrder(*lim_req.Sort)
		if err != nil {
			return "", err
		}
	}

	limit_query, err := limitQuery(lim_req, settings)
	if err != nil {
		return "", err
	}

	query := fmt.Sprintf(`
		SELECT `+multisigOrderColumns+`
		FROM multisig_orders
		%s
		ORDER BY id %s %s`,
		whereClause, sort_order, limit_query)

	return query, nil
}

func queryMultisigImpl(query string, conn SQLQueryer, settings models.RequestSettings) ([]models.Multisig, error) {
	ctx, cancel := requestContext(settings)
	defer cancel()

	rows, err := conn.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	multisigs := []models.Multisig{}
	for rows.Next() {
		multisig, err := parse.ScanMultisig(rows)
		if err != nil {
			return nil, err
		}
		multisigs = append(multisigs, *multisig)
	}

	return multisigs, rows.Err()
}

func forEachMultisigOrder(query string, conn SQLQueryer, settings models.RequestSettings, add func(*models.MultisigOrder), args ...any) error {
	ctx, cancel := requestContext(settings)
	defer cancel()

	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		order, err := parse.ScanMultisigOrder(rows)
		if err != nil {
			return err
		}
		add(order)
	}

	return rows.Err()
}

func loadMultisigOrders(multisigs []models.Multisig, conn SQLQueryer, settings models.RequestSettings) error {
	if len(multisigs) == 0 {
		return nil
	}
	addresses := make([]string, len(multisigs))
	byAddress := make(map[models.AccountAddress]*models.Multisig, len(multisigs))
	for i := range multisigs {
		wallet := &multisigs[i]
		addresses[i] = string(wallet.Address)
		byAddress[wallet.Address] = wallet
	}

	// Limit each wallet's index range independently. Append directly to the
	// page so wallets with no matching orders retain ScanMultisig's empty list.
	const query = `SELECT ` + multisigOrderColumns + `
		FROM unnest($1::tonaddr[]) WITH ORDINALITY AS w(wallet, pos)
		CROSS JOIN LATERAL (
			SELECT * FROM multisig_orders WHERE multisig_address = w.wallet
			ORDER BY id LIMIT 10000
		) o
		ORDER BY w.pos, o.id`
	return forEachMultisigOrder(query, conn, settings, func(order *models.MultisigOrder) {
		wallet := byAddress[order.MultisigAddress]
		wallet.Orders = append(wallet.Orders, *order)
	}, addresses)
}

func (db *DbClient) QueryMultisigs(
	multisig_req models.MultisigRequest,
	settings models.RequestSettings,
) ([]models.Multisig, models.AddressBook, error) {
	query, err := buildMultisigQuery(multisig_req, settings)
	if err != nil {
		return nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	conn, releaseConn, err := db.stateSnapshot(settings)
	if err != nil {
		return nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer releaseConn()

	multisigs, err := queryMultisigImpl(query, conn, settings)
	if err != nil {
		log.Println(query)
		return nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	if multisig_req.IncludeOrders == nil || *multisig_req.IncludeOrders {
		if err := loadMultisigOrders(multisigs, conn, settings); err != nil {
			return nil, nil, models.IndexError{Code: 500, Message: err.Error()}
		}
	}
	if settings.NoAddressBook || len(multisigs) == 0 {
		return multisigs, models.AddressBook{}, nil
	}

	// Collect addresses for address book
	addr_set := make(map[models.AccountAddress]bool)
	for _, multisig := range multisigs {
		addr_set[multisig.Address] = true
		for _, signer := range multisig.Signers {
			addr_set[signer] = true
		}
		for _, proposer := range multisig.Proposers {
			addr_set[proposer] = true
		}
		for _, order := range multisig.Orders {
			addr_set[order.Address] = true
			for _, signer := range order.Signers {
				addr_set[signer] = true
			}
		}
	}

	addr_list := make([]models.AccountAddress, 0, len(addr_set))
	for addr := range addr_set {
		addr_list = append(addr_list, addr)
	}
	book, err := QueryAddressBookImpl(addr_list, conn, settings)
	if err != nil {
		return nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	return multisigs, book, nil
}

func (db *DbClient) QueryMultisigOrders(
	order_req models.MultisigOrderRequest,
	settings models.RequestSettings,
) ([]models.MultisigOrder, models.AddressBook, error) {
	query, err := buildMultisigOrderQuery(order_req, settings)
	if err != nil {
		return nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	conn, releaseConn, err := db.stateSnapshot(settings)
	if err != nil {
		return nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer releaseConn()

	orders := []models.MultisigOrder{}
	err = forEachMultisigOrder(query, conn, settings, func(order *models.MultisigOrder) {
		orders = append(orders, *order)
	})
	if err != nil {
		log.Println(query)
		return nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	if order_req.ParseActions != nil && *order_req.ParseActions {
		for i := range orders {
			if orders[i].OrderBoc != nil {
				orderActions, err := parse.ParseOrder(*orders[i].OrderBoc)
				if err != nil {
					log.Println("Failed to parse multisig order", orders[i].Address, err)
					orders[i].Actions = nil
				}
				orders[i].Actions = orderActions
			}
		}
	}

	if settings.NoAddressBook || len(orders) == 0 {
		return orders, models.AddressBook{}, nil
	}
	addr_set := collectMultisigOrderAddresses(orders)
	addr_list := make([]models.AccountAddress, 0, len(addr_set))
	for addr := range addr_set {
		addr_list = append(addr_list, addr)
	}
	book, err := QueryAddressBookImpl(addr_list, conn, settings)
	if err != nil {
		return nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	return orders, book, nil
}

func collectMultisigOrderAddresses(orders []models.MultisigOrder) map[models.AccountAddress]bool {
	addrSet := make(map[models.AccountAddress]bool)
	addAddr := func(a *models.AccountAddress) {
		if a != nil && len(*a) > 0 {
			addrSet[*a] = true
		}
	}
	for _, order := range orders {
		addrSet[order.Address] = true
		for _, signer := range order.Signers {
			addrSet[signer] = true
		}
		addAddr(&order.MultisigAddress)
		// parse actions bodies
		for _, action := range order.Actions {
			addAddr(action.Destination)
			if action.ParsedBody == nil {
				continue
			}
			body := *action.ParsedBody
			switch b := body.(type) {
			case *models.JettonTransferBody:
				addAddr(b.Destination)
				addAddr(b.Response)
				if b.StonfiSwapBody != nil {
					if jw, ok := b.StonfiSwapBody["jetton_wallet"].(*models.AccountAddress); ok {
						addAddr(jw)
					}
					if ua, ok := b.StonfiSwapBody["user_address"].(*models.AccountAddress); ok {
						addAddr(ua)
					}
				}
			case *models.NFTTransferBody:
				addAddr(b.NewOwner)
				addAddr(b.ResponseDestination)
			case *models.JettonBurnBody:
				addAddr(b.ResponseDestination)
			case *models.JettonMinterBody:
				addAddr(b.ToAddress)
			case *models.JettonChangeAdminBody:
				addAddr(b.NewAdminAddr)
			case *models.JettonCallToBody:
				addAddr(b.ToAddress)
			case *models.SingleNominatorChangeValidatorBody:
				addAddr(b.ValidatorAddress)
			case *models.VestingInternalTransferBody:
				addAddr(b.Destination)
			case *models.MultisigUpdateParamsBody:
				for _, a := range b.NewSigners {
					addAddr(a)
				}
				for _, a := range b.NewProposers {
					addAddr(a)
				}
			}
		}
	}
	return addrSet
}
