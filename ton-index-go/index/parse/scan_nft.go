package parse

import (
	"github.com/jackc/pgx/v5"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

func ScanNFTCollection(row pgx.Row) (*models.NFTCollection, error) {
	var res models.NFTCollection
	err := row.Scan(&res.Address, &res.NextItemIndex, &res.OwnerAddress, &res.CollectionContent,
		&res.DataHash, &res.CodeHash, &res.LastTransactionLt)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

func ScanNFTItem(row pgx.Row) (*models.NFTItem, error) {
	var res models.NFTItem
	err := row.Scan(&res.Address, &res.Init, &res.Index, &res.CollectionAddress,
		&res.OwnerAddress, &res.Content, &res.LastTransactionLt, &res.CodeHash, &res.DataHash)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

type nftListing struct {
	saleAddress, saleOwner       *models.AccountAddress
	auctionAddress, auctionOwner *models.AccountAddress
	telemintAddress              *models.AccountAddress
}

func (l nftListing) apply(item *models.NFTItem) {
	switch {
	case l.saleAddress != nil:
		item.OnSale = true
		item.SaleContractAddress = l.saleAddress
		item.RealOwner = l.saleOwner
	case l.auctionAddress != nil:
		item.OnSale = true
		item.AuctionContractAddress = l.auctionAddress
		item.RealOwner = l.auctionOwner
	case l.telemintAddress != nil:
		item.OnSale = true
	}
}

func nftCollection(col models.NFTCollectionNullable) *models.NFTCollection {
	if col.Address == nil {
		return nil
	}
	res := &models.NFTCollection{
		Address:           *col.Address,
		OwnerAddress:      col.OwnerAddress,
		CollectionContent: col.CollectionContent,
	}
	if col.NextItemIndex != nil {
		res.NextItemIndex = *col.NextItemIndex
	}
	if col.DataHash != nil {
		res.DataHash = *col.DataHash
	}
	if col.CodeHash != nil {
		res.CodeHash = *col.CodeHash
	}
	if col.LastTransactionLt != nil {
		res.LastTransactionLt = *col.LastTransactionLt
	}
	return res
}

func ScanNFTItemWithCollection(row pgx.Row) (*models.NFTItem, error) {
	var res models.NFTItem
	var col models.NFTCollectionNullable
	var listing nftListing
	err := row.Scan(&res.Address, &res.Init, &res.Index, &res.CollectionAddress,
		&res.OwnerAddress, &res.Content, &res.LastTransactionLt, &res.CodeHash, &res.DataHash,
		&col.Address, &col.NextItemIndex, &col.OwnerAddress, &col.CollectionContent,
		&col.DataHash, &col.CodeHash, &col.LastTransactionLt,
		&listing.saleAddress, &listing.saleOwner, &listing.auctionAddress, &listing.auctionOwner,
		&listing.telemintAddress)
	if err != nil {
		return nil, err
	}
	res.Collection = nftCollection(col)
	listing.apply(&res)
	return &res, nil
}

func ScanNFTTransfer(row pgx.Row) (*models.NFTTransfer, error) {
	var res models.NFTTransfer
	err := row.Scan(&res.TransactionHash, &res.TransactionLt, &res.TransactionNow, &res.TransactionAborted,
		&res.QueryId, &res.NftItemAddress, &res.NftItemIndex, &res.NftCollectionAddress,
		&res.OldOwner, &res.NewOwner, &res.ResponseDestination, &res.CustomPayload,
		&res.ForwardAmount, &res.ForwardPayload, &res.TraceId)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// ScanNFTSale reads the source-specific sale fields followed by the same
// current item, collection and listing columns used by /nft/items.
func ScanNFTSale(row pgx.Row, raw *models.RawNFTSale, fields ...any) (*models.NFTSale, error) {
	var listing nftListing
	err := row.Scan(append(fields,
		&raw.NftItemAddress, &raw.NftItemInit, &raw.NftItemIndex, &raw.NftItemCollectionAddress,
		&raw.NftItemOwnerAddress, &raw.NftItemContent, &raw.NftItemLastTransactionLt,
		&raw.NftItemCodeHash, &raw.NftItemDataHash,
		&raw.CollectionAddress, &raw.CollectionNextItemIndex, &raw.CollectionOwnerAddress,
		&raw.CollectionContent, &raw.CollectionDataHash, &raw.CollectionCodeHash, &raw.CollectionLastTransactionLt,
		&listing.saleAddress, &listing.saleOwner, &listing.auctionAddress, &listing.auctionOwner,
		&listing.telemintAddress)...)
	if err != nil {
		return nil, err
	}
	if raw.Type == "telemint" {
		raw.NftAddress = &raw.Address
		// Keep the synthetic item only when the snapshot lacks the NFT interface.
		if raw.NftItemAddress == nil {
			raw.NftItemAddress = &raw.Address
			if raw.TokenName != nil {
				raw.NftItemInit = new(true)
				raw.NftItemIndex = raw.TokenName
			}
			raw.NftItemLastTransactionLt = raw.LastTransactionLt
			raw.NftItemCodeHash = raw.CodeHash
			raw.NftItemDataHash = raw.DataHash
		}
	}
	sale, err := ParseNFTSale(raw)
	if err != nil {
		return nil, err
	}
	if sale.NftItem != nil {
		listing.apply(sale.NftItem)
	}
	return sale, nil
}

func ParseNFTSale(raw *models.RawNFTSale) (*models.NFTSale, error) {
	var sale models.NFTSale

	sale.Type = raw.Type
	sale.Address = raw.Address
	sale.NftAddress = raw.NftAddress
	sale.NftOwnerAddress = raw.NftOwnerAddress
	sale.MarketplaceAddress = raw.MarketplaceAddress
	sale.CreatedAt = raw.CreatedAt
	sale.LastTransactionLt = raw.LastTransactionLt
	sale.CodeHash = raw.CodeHash
	sale.DataHash = raw.DataHash

	switch raw.Type {
	case "getgems_sale":
		var details models.NFTSaleDetailsGetgemsSale
		details.IsComplete = raw.IsComplete
		details.FullPrice = raw.FullPrice
		details.MarketplaceFeeAddress = raw.MarketplaceFeeAddress
		details.MarketplaceFee = raw.MarketplaceFee
		details.RoyaltyAddress = raw.RoyaltyAddress
		details.RoyaltyAmount = raw.RoyaltyAmount
		sale.Details = &details
	case "getgems_auction":
		var details models.NFTSaleDetailsGetgemsAuction
		details.EndFlag = raw.EndFlag
		details.EndTime = raw.EndTime
		details.LastBid = raw.LastBid
		details.LastMember = raw.LastMember
		details.MinStep = raw.MinStep
		details.MpFeeAddress = raw.MpFeeAddress
		details.MpFeeFactor = raw.MpFeeFactor
		details.MpFeeBase = raw.MpFeeBase
		details.RoyaltyFeeAddress = raw.RoyaltyFeeAddress
		details.RoyaltyFeeFactor = raw.RoyaltyFeeFactor
		details.RoyaltyFeeBase = raw.RoyaltyFeeBase
		details.MaxBid = raw.MaxBid
		details.MinBid = raw.MinBid
		details.LastBidAt = raw.LastBidAt
		details.IsCanceled = raw.IsCanceled
		sale.Details = &details
	case "telemint":
		var details models.NFTSaleDetailsTeleitem
		details.TokenName = raw.TokenName
		details.BidderAddress = raw.BidderAddress
		details.Bid = raw.Bid
		details.BidTs = raw.BidTs
		details.MinBid = raw.TelemintMinBid
		details.EndTime = raw.TelemintEndTime
		details.BeneficiaryAddress = raw.BeneficiaryAddress
		details.InitialMinBid = raw.InitialMinBid
		details.MaxBid = raw.TelemintMaxBid
		details.MinBidStep = raw.MinBidStep
		details.MinExtendTime = raw.MinExtendTime
		details.Duration = raw.Duration
		details.RoyaltyNumerator = raw.RoyaltyNumerator
		details.RoyaltyDenominator = raw.RoyaltyDenominator
		details.RoyaltyDestination = raw.RoyaltyDestination
		sale.Details = &details
	}

	if raw.NftItemAddress != nil {
		sale.NftItem = new(models.NFTItem)
		sale.NftItem.Address = *raw.NftItemAddress
		if raw.NftItemInit != nil {
			sale.NftItem.Init = *raw.NftItemInit
		}
		if raw.NftItemIndex != nil {
			sale.NftItem.Index = *raw.NftItemIndex
		}
		sale.NftItem.CollectionAddress = raw.NftItemCollectionAddress
		sale.NftItem.OwnerAddress = raw.NftItemOwnerAddress
		sale.NftItem.Content = raw.NftItemContent
		if raw.NftItemLastTransactionLt != nil {
			sale.NftItem.LastTransactionLt = *raw.NftItemLastTransactionLt
		}
		if raw.NftItemCodeHash != nil {
			sale.NftItem.CodeHash = *raw.NftItemCodeHash
		}
		if raw.NftItemDataHash != nil {
			sale.NftItem.DataHash = *raw.NftItemDataHash
		}

		sale.NftItem.Collection = nftCollection(models.NFTCollectionNullable{
			Address:           raw.CollectionAddress,
			NextItemIndex:     raw.CollectionNextItemIndex,
			OwnerAddress:      raw.CollectionOwnerAddress,
			CollectionContent: raw.CollectionContent,
			DataHash:          raw.CollectionDataHash,
			CodeHash:          raw.CollectionCodeHash,
			LastTransactionLt: raw.CollectionLastTransactionLt,
		})
	}

	return &sale, nil
}
