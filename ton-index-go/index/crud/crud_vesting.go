package crud

import "github.com/toncenter/ton-indexer/ton-index-go/index/models"

func (db *DbClient) QueryVestingContracts(
	req models.VestingContractsRequest,
	settings models.RequestSettings,
) ([]models.VestingInfo, models.AddressBook, error) {

	if len(req.ContractAddress) == 0 && len(req.WalletAddress) == 0 {
		return nil, nil, models.IndexError{Code: 422, Message: "at least one of contract_address or wallet_address is required"}
	}

	if len(req.ContractAddress) > 0 && len(req.WalletAddress) > 0 {
		return nil, nil, models.IndexError{Code: 422, Message: "only one of contract_address or wallet_address should be specified"}
	}

	query, addresses, err := buildVestingContractsQuery(req, settings)
	if err != nil {
		return nil, nil, err
	}

	conn, releaseConn, err := db.stateSnapshot(settings)
	if err != nil {
		return nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer releaseConn()

	vestings, err := queryVestingContractsImpl(query, addresses, conn, settings)
	if err != nil {
		return nil, nil, err
	}

	book := models.AddressBook{}
	if !settings.NoAddressBook {
		addr_list := []models.AccountAddress{}
		for _, v := range vestings {
			if v.Address != nil {
				addr_list = append(addr_list, *v.Address)
			}
			if v.SenderAddress != nil {
				addr_list = append(addr_list, *v.SenderAddress)
			}
			if v.OwnerAddress != nil {
				addr_list = append(addr_list, *v.OwnerAddress)
			}
			addr_list = append(addr_list, v.Whitelist...)
		}

		addr_list = uniqueAccountAddresses(addr_list)
		if len(addr_list) > 0 {
			book, err = QueryAddressBookImpl(addr_list, conn, settings)
			if err != nil {
				return nil, nil, models.IndexError{Code: 500, Message: err.Error()}
			}
		}
	}

	return vestings, book, nil
}

func buildVestingContractsQuery(req models.VestingContractsRequest, settings models.RequestSettings) (string, []string, error) {
	limit, err := limitQuery(req.GetLimitParams(), settings)
	if err != nil {
		return "", nil, err
	}

	addresses := req.ContractAddress
	filter := `address = ANY($1::tonaddr[])`
	if len(req.WalletAddress) > 0 {
		addresses = req.WalletAddress
		filter = `owner_address = ANY($1::tonaddr[]) OR vesting_sender_address = ANY($1::tonaddr[])`
		if req.CheckWhitelist != nil && *req.CheckWhitelist {
			// Each branch can use its own wallet index. IN keeps a contract
			// matching multiple roles or wallets in just one page position.
			filter = `address IN (
				SELECT address FROM vesting_contracts WHERE ` + filter + `
				UNION ALL
				SELECT vesting_contract_address FROM vesting_whitelist WHERE wallet_address = ANY($1::tonaddr[])
			)`
		}
	}

	// Page live contracts before reading their full lists. The whitelist
	// primary key supplies wallet order within each contract.
	query := `SELECT v.address, v.vesting_start_time, v.vesting_total_duration, v.unlock_period, v.cliff_duration,
			v.vesting_sender_address, v.owner_address, v.vesting_total_amount,
			ARRAY(SELECT w.wallet_address FROM vesting_whitelist w
				WHERE w.vesting_contract_address = v.address ORDER BY w.wallet_address)
		FROM (SELECT * FROM vesting_contracts WHERE ` + filter + ` ORDER BY id` + limit + `) v
		ORDER BY v.id`
	return query, tonaddrArrayParam(addresses), nil
}

func queryVestingContractsImpl(query string, addresses []string, conn SQLQueryer, settings models.RequestSettings) ([]models.VestingInfo, error) {
	ctx, cancel := requestContext(settings)
	defer cancel()
	rows, err := conn.Query(ctx, query, addresses)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer rows.Close()

	vestings := []models.VestingInfo{}
	for rows.Next() {
		var v models.VestingInfo
		if err := rows.Scan(&v.Address, &v.StartTime, &v.TotalDuration, &v.UnlockPeriod, &v.CliffDuration,
			&v.SenderAddress, &v.OwnerAddress, &v.TotalAmount, &v.Whitelist); err != nil {
			return nil, models.IndexError{Code: 500, Message: err.Error()}
		}
		if v.Whitelist == nil {
			v.Whitelist = []models.AccountAddress{}
		}
		vestings = append(vestings, v)
	}
	if err := rows.Err(); err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	return vestings, nil
}
