package crud

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
)

const nftSaleJoins = `
	LEFT JOIN nft_collections C ON N.collection_address = C.address` + nftGetgemsJoins

func queryNFTSaleRows(query string, addresses []models.AccountAddress, conn SQLQueryer, settings models.RequestSettings,
	scan func(pgx.Row) (*models.NFTSale, error)) ([]models.NFTSale, error) {
	ctx, cancel_ctx := context.WithTimeout(context.Background(), settings.Timeout)
	defer cancel_ctx()

	rows, err := conn.Query(ctx, query, tonaddrArrayParam(addresses))
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer rows.Close()

	results := []models.NFTSale{}
	for rows.Next() {
		sale, err := scan(rows)
		if err != nil {
			return nil, models.IndexError{Code: 500, Message: err.Error()}
		}
		results = append(results, *sale)
	}

	if rows.Err() != nil {
		return nil, models.IndexError{Code: 500, Message: rows.Err().Error()}
	}

	return results, nil
}

func queryGetgemsSalesImpl(addresses []models.AccountAddress, conn SQLQueryer, settings models.RequestSettings) ([]models.NFTSale, error) {
	const query = `
		SELECT s.address, s.nft_address, s.nft_owner_address, s.marketplace_address,
			s.created_at, s.last_transaction_lt, s.code_hash, s.data_hash,
			s.is_complete, s.full_price, s.marketplace_fee_address, s.marketplace_fee,
			s.royalty_address, s.royalty_amount,` + nftItemWithCollectionColumns + `
		FROM getgems_nft_sales s
		LEFT JOIN nft_items N ON s.nft_address = N.address` + nftSaleJoins + nftTelemintJoin + `
		WHERE s.address = ANY($1::tonaddr[])`
	return queryNFTSaleRows(query, addresses, conn, settings, func(row pgx.Row) (*models.NFTSale, error) {
		raw := models.RawNFTSale{Type: "getgems_sale"}
		return parse.ScanNFTSale(row, &raw,
			&raw.Address, &raw.NftAddress, &raw.NftOwnerAddress, &raw.MarketplaceAddress,
			&raw.CreatedAt, &raw.LastTransactionLt, &raw.CodeHash, &raw.DataHash,
			&raw.IsComplete, &raw.FullPrice, &raw.MarketplaceFeeAddress, &raw.MarketplaceFee,
			&raw.RoyaltyAddress, &raw.RoyaltyAmount)
	})
}

func queryGetgemsAuctionsImpl(addresses []models.AccountAddress, conn SQLQueryer, settings models.RequestSettings) ([]models.NFTSale, error) {
	const query = `
		SELECT a.address, a.nft_addr, a.nft_owner, a.mp_addr,
			a.created_at, a.last_transaction_lt, a.code_hash, a.data_hash,
			a.end_flag, a.end_time, a.last_bid, a.last_member, a.min_step,
			a.mp_fee_addr, a.mp_fee_factor, a.mp_fee_base,
			a.royalty_fee_addr, a.royalty_fee_factor, a.royalty_fee_base,
			a.max_bid, a.min_bid, a.last_bid_at, a.is_canceled,` + nftItemWithCollectionColumns + `
		FROM getgems_nft_auctions a
		LEFT JOIN nft_items N ON a.nft_addr = N.address` + nftSaleJoins + nftTelemintJoin + `
		WHERE a.address = ANY($1::tonaddr[])`
	return queryNFTSaleRows(query, addresses, conn, settings, func(row pgx.Row) (*models.NFTSale, error) {
		raw := models.RawNFTSale{Type: "getgems_auction"}
		return parse.ScanNFTSale(row, &raw,
			&raw.Address, &raw.NftAddress, &raw.NftOwnerAddress, &raw.MarketplaceAddress,
			&raw.CreatedAt, &raw.LastTransactionLt, &raw.CodeHash, &raw.DataHash,
			&raw.EndFlag, &raw.EndTime, &raw.LastBid, &raw.LastMember, &raw.MinStep,
			&raw.MpFeeAddress, &raw.MpFeeFactor, &raw.MpFeeBase,
			&raw.RoyaltyFeeAddress, &raw.RoyaltyFeeFactor, &raw.RoyaltyFeeBase,
			&raw.MaxBid, &raw.MinBid, &raw.LastBidAt, &raw.IsCanceled)
	})
}

func queryTelemintImpl(addresses []models.AccountAddress, conn SQLQueryer, settings models.RequestSettings) ([]models.NFTSale, error) {
	const query = `
		SELECT T.address, T.token_name, T.bidder_address, T.bid, T.bid_ts, T.min_bid, T.end_time,
			T.beneficiary_address, T.initial_min_bid, T.max_bid, T.min_bid_step, T.min_extend_time,
			T.duration, T.royalty_numerator, T.royalty_denominator, T.royalty_destination,
			T.last_transaction_lt, T.code_hash, T.data_hash,` + nftItemWithCollectionColumns + `
		FROM telemint_nft_items T
		LEFT JOIN nft_items N ON T.address = N.address` + nftSaleJoins + `
		WHERE T.address = ANY($1::tonaddr[]) AND ` + activeTelemint
	return queryNFTSaleRows(query, addresses, conn, settings, func(row pgx.Row) (*models.NFTSale, error) {
		raw := models.RawNFTSale{Type: "telemint"}
		return parse.ScanNFTSale(row, &raw,
			&raw.Address, &raw.TokenName, &raw.BidderAddress, &raw.Bid, &raw.BidTs, &raw.TelemintMinBid, &raw.TelemintEndTime,
			&raw.BeneficiaryAddress, &raw.InitialMinBid, &raw.TelemintMaxBid, &raw.MinBidStep, &raw.MinExtendTime,
			&raw.Duration, &raw.RoyaltyNumerator, &raw.RoyaltyDenominator, &raw.RoyaltyDestination,
			&raw.LastTransactionLt, &raw.CodeHash, &raw.DataHash)
	})
}

func queryNFTSalesImpl(addresses []models.AccountAddress, conn SQLQueryer, settings models.RequestSettings) ([]models.NFTSale, error) {
	// Query all three sources
	sales, err := queryGetgemsSalesImpl(addresses, conn, settings)
	if err != nil {
		return nil, err
	}

	auctions, err := queryGetgemsAuctionsImpl(addresses, conn, settings)
	if err != nil {
		return nil, err
	}

	telemint, err := queryTelemintImpl(addresses, conn, settings)
	if err != nil {
		return nil, err
	}

	sales = append(sales, auctions...)
	return append(sales, telemint...), nil
}

func (db *DbClient) QueryNFTSales(
	sales_req models.NFTSalesRequest,
	settings models.RequestSettings,
) ([]models.NFTSale, models.AddressBook, models.Metadata, error) {
	if len(sales_req.Address) == 0 {
		return nil, nil, nil, models.IndexError{Code: 422, Message: "at least 1 address required"}
	}

	if len(sales_req.Address) > 1000 {
		return nil, nil, nil, models.IndexError{Code: 422, Message: "maximum 1000 addresses allowed"}
	}

	conn, releaseConn, err := db.stateSnapshot(settings)
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer releaseConn()

	res, err := queryNFTSalesImpl(sales_req.Address, conn, settings)
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	addr_list := []models.AccountAddress{}

	// Collect all addresses for AddressBook and Metadata
	for _, sale := range res {
		addr_list = append(addr_list, sale.Address)
		if sale.NftAddress != nil {
			addr_list = append(addr_list, *sale.NftAddress)
		}
		if sale.NftOwnerAddress != nil {
			addr_list = append(addr_list, *sale.NftOwnerAddress)
		}
		if sale.MarketplaceAddress != nil {
			addr_list = append(addr_list, *sale.MarketplaceAddress)
		}

		// Collect addresses from Details based on type
		switch sale.Type {
		case "getgems_sale":
			if details, ok := sale.Details.(*models.NFTSaleDetailsGetgemsSale); ok {
				if details.MarketplaceFeeAddress != nil {
					addr_list = append(addr_list, *details.MarketplaceFeeAddress)
				}
				if details.RoyaltyAddress != nil {
					addr_list = append(addr_list, *details.RoyaltyAddress)
				}
			}
		case "getgems_auction":
			if details, ok := sale.Details.(*models.NFTSaleDetailsGetgemsAuction); ok {
				if details.LastMember != nil {
					addr_list = append(addr_list, *details.LastMember)
				}
				if details.MpFeeAddress != nil {
					addr_list = append(addr_list, *details.MpFeeAddress)
				}
				if details.RoyaltyFeeAddress != nil {
					addr_list = append(addr_list, *details.RoyaltyFeeAddress)
				}
			}
		case "telemint":
			if details, ok := sale.Details.(*models.NFTSaleDetailsTeleitem); ok {
				if details.BidderAddress != nil {
					addr_list = append(addr_list, *details.BidderAddress)
				}
				if details.BeneficiaryAddress != nil {
					addr_list = append(addr_list, *details.BeneficiaryAddress)
				}
				if details.RoyaltyDestination != nil {
					addr_list = append(addr_list, *details.RoyaltyDestination)
				}
			}
		}

		// Add NFT item and collection addresses
		if sale.NftItem != nil {
			addr_list = appendNFTItemAddresses(addr_list, sale.NftItem)
		}
	}

	book, metadata, err := enrichState(conn, uniqueAccountAddresses(addr_list), settings)
	return res, book, metadata, err
}
