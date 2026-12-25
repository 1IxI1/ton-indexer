package models

import (
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/toncenter/ton-indexer/ton-index-go/index/crud"
	"github.com/toncenter/ton-indexer/ton-index-go/index/detect"
	"github.com/toncenter/ton-indexer/ton-index-go/index/emulated"
	indexModels "github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"

	msgpack "github.com/vmihailenco/msgpack/v5"
)

func convertHashToLocal(h *indexModels.HashType) *Hash {
	if h == nil {
		return nil
	}
	hash, err := FromBase64(string(*h))
	if err != nil {
		log.Printf("failed to convert base64 string to [32]byte: %s", err.Error())
		return nil
	}
	return &hash
}

func ConvertHashToIndex(h *Hash) *indexModels.HashType {
	if h == nil {
		return nil
	}
	hash := indexModels.HashType(h.Base64())
	return &hash
}

func MsgPackAccountStateToIndexAccountState(accountState AccountState) indexModels.AccountState {
	balance := strconv.FormatUint(accountState.Balance, 10)
	return indexModels.AccountState{
		Hash:          *ConvertHashToIndex(&accountState.Hash),
		Balance:       &balance,
		AccountStatus: &accountState.AccountStatus,
		FrozenHash:    ConvertHashToIndex(accountState.FrozenHash),
		DataHash:      ConvertHashToIndex(accountState.DataHash),
		CodeHash:      ConvertHashToIndex(accountState.CodeHash),
	}
}

func convertToIndexAccountState(hash *indexModels.HashType, accountStates map[Hash]*AccountState) *indexModels.AccountState {
	if hash == nil {
		return nil
	}

	localHash := convertHashToLocal(hash)
	if localHash == nil {
		log.Println("failed to convert base64 string to [32]byte")
		return nil
	}

	accountState, ok := accountStates[*localHash]
	if !ok {
		return nil
	}
	indexAccountState := MsgPackAccountStateToIndexAccountState(*accountState)
	return &indexAccountState
}

// Assemble the single emulated trace directly from the decoded nodes. Building
// a pending context here would also decode every action for later reuse.
func assembleTrace(trace *emulated.Trace) (*indexModels.Trace, error) {
	result := &indexModels.Trace{
		Transactions:      make(map[indexModels.HashType]*indexModels.Transaction, len(trace.Nodes)),
		TransactionsOrder: make([]indexModels.HashType, 0, len(trace.Nodes)),
	}
	externalHash := indexModels.HashType(trace.ExternalHash)
	var messages []*indexModels.Message
	for i := range trace.Nodes {
		node := &trace.Nodes[i]
		if !node.Emulated {
			continue
		}
		tx, err := node.ToTransaction()
		if err != nil {
			return nil, err
		}
		tx.TraceExternalHash = &externalHash
		msgs, err := node.ToMessages()
		if err != nil {
			return nil, err
		}
		messages = append(messages, msgs...)
		for _, msg := range msgs {
			if msg.Direction == "in" {
				tx.InMsg = msg
			} else {
				tx.OutMsgs = append(tx.OutMsgs, msg)
			}
		}
		if len(tx.OutMsgs) > 1 {
			sort.SliceStable(tx.OutMsgs, func(i, j int) bool {
				a, b := tx.OutMsgs[i].CreatedLt, tx.OutMsgs[j].CreatedLt
				return b != nil && (a == nil || *a < *b)
			})
		}
		result.TransactionsOrder = append(result.TransactionsOrder, tx.Hash)
		result.Transactions[tx.Hash] = tx
	}
	if len(messages) > 0 {
		if err := detect.MarkMessagesByPtr(messages); err != nil {
			log.Printf("failed to mark messages for trace %s: %v", trace.ExternalHash, err)
		}
	}
	root, err := parse.AssembleTraceTxsFromMap(&result.TransactionsOrder, &result.Transactions)
	if root == nil {
		return nil, fmt.Errorf("missing emulated trace root")
	}
	if err != nil {
		log.Printf("failed to assemble trace transactions: %s", err.Error())
	}
	result.Trace = root
	return result, nil
}

func visibleActions(actions []emulated.Action, supportedTypes []string) []*emulated.Action {
	if len(actions) == 0 {
		return nil
	}
	supported := make(map[string]bool, len(supportedTypes))
	for _, name := range supportedTypes {
		supported[name] = true
	}

	// Match EmulatedTracesContext.GetActions even for ties: sort the full
	// sequence by end and start LT before removing hidden actions.
	ordered := make([]*emulated.Action, len(actions))
	for i := range actions {
		ordered[i] = &actions[i]
	}
	lt := func(value *uint64) int64 {
		if value == nil {
			return 0
		}
		return int64(*value)
	}
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if lt(a.EndLt) == lt(b.EndLt) {
			return lt(a.StartLt) > lt(b.StartLt)
		}
		return lt(a.EndLt) > lt(b.EndLt)
	})
	return slices.DeleteFunc(ordered, func(action *emulated.Action) bool {
		return !supported[action.Type] || slices.ContainsFunc(action.AncestorType, func(name string) bool {
			return supported[name]
		})
	})
}

func TransformToAPIResponse(hset map[string]string, enrichmentReader crud.EnrichmentReader,
	isTestnet bool, dnsSelfAssignedOnly bool, includeAddressBook bool, includeMetadata bool, supportedActionTypes []string) (*EmulateTraceResponse, error) {
	decoded, err := emulated.ConvertHSet(hset, hset["root_node"])
	if err != nil {
		return nil, fmt.Errorf("failed to decode trace: %w", err)
	}
	trace, err := assembleTrace(&decoded)
	if err != nil {
		return nil, fmt.Errorf("failed to get trace transactions: %w", err)
	}

	visible := visibleActions(decoded.Actions, supportedActionTypes)
	actions := make([]*indexModels.Action, 0, len(visible))
	addr_map := map[indexModels.AccountAddress]bool{}
	for _, row := range visible {
		rawAction, err := row.ToRawAction()
		if err != nil {
			if errors.Is(err, parse.ErrPayloadDecode) {
				log.Printf("failed to decode emulated action trace_id=%s action_id=%s: %v", decoded.ExternalHash, row.ActionId, err)
				continue
			}
			return nil, fmt.Errorf("failed to convert action: %w", err)
		}
		parse.CollectAddressesFromAction(&addr_map, rawAction)

		action, err := parse.ParseRawAction(rawAction)
		if err != nil {
			return nil, fmt.Errorf("failed to parse raw action: %w", err)
		}
		actions = append(actions, action)
	}

	var accountStates map[Hash]*AccountState
	err = msgpack.Unmarshal([]byte(hset["account_states"]), &accountStates)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal account states: %w", err)
	}

	// iterate transactions and fill account states
	for _, tx := range trace.Transactions {
		if tx.AccountStateBefore != nil {
			tx.AccountStateBefore = convertToIndexAccountState(&tx.AccountStateHashBefore, accountStates)
		}
		if tx.AccountStateAfter != nil {
			tx.AccountStateAfter = convertToIndexAccountState(&tx.AccountStateHashAfter, accountStates)
		}
		addr_map[tx.Account] = true
	}

	var book *indexModels.AddressBook = nil
	var metadata *indexModels.Metadata = nil
	if includeAddressBook || includeMetadata {
		if enrichmentReader == nil {
			return nil, fmt.Errorf("address book and metadata are not available")
		}

		addresses := slices.Collect(maps.Keys(addr_map))
		// Read both parts of the response from the same state snapshot.
		bookVal, metadataVal, err := enrichmentReader.QueryEnrichment(addresses, addresses, indexModels.RequestSettings{
			Timeout:             3 * time.Second,
			IsTestnet:           isTestnet,
			DnsSelfAssignedOnly: dnsSelfAssignedOnly,
			NoAddressBook:       !includeAddressBook,
			NoMetadata:          !includeMetadata,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to enrich trace: %w", err)
		}
		if includeAddressBook {
			book = &bookVal
		}
		if includeMetadata {
			// append raw interfaces data to metadata (e.g. token is being deployed in emulated trace)
			for _, addr := range addresses {
				interfacesMsgPacked, hasInterfaces := hset[addr.String()]
				if !hasInterfaces {
					continue
				}
				err = appendRawInterfacesDataToMetadata(addr, interfacesMsgPacked, &metadataVal)
				if err != nil {
					return nil, fmt.Errorf("failed to convert raw interfaces to metadata: %w", err)
				}
			}

			metadata = &metadataVal
		}
	}

	mcBlockSeqno, err := strconv.ParseUint(hset["mc_block_seqno"], 10, 32)
	if err != nil {
		return nil, fmt.Errorf("failed to convert mc_block_seqno to int: %w", err)
	}

	var codeCellsPointer *map[Hash]string
	if codeCells, ok := hset["code_cells"]; ok {
		var codeCellsMap map[Hash]string
		err = msgpack.Unmarshal([]byte(codeCells), &codeCellsMap)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal code cells: %w", err)
		}
		codeCellsPointer = &codeCellsMap
	}

	var dataCellsPointer *map[Hash]string
	if dataCells, ok := hset["data_cells"]; ok {
		var dataCellsMap map[Hash]string
		err = msgpack.Unmarshal([]byte(dataCells), &dataCellsMap)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal data cells: %w", err)
		}
		dataCellsPointer = &dataCellsMap
	}

	var depthLimitExceeded bool
	if depthLimit, ok := hset["depth_limit_exceeded"]; ok {
		depthLimitExceeded, err = strconv.ParseBool(depthLimit)
		if err != nil {
			return nil, fmt.Errorf("failed to convert depth_limit_exceeded to bool: %w", err)
		}
	}

	response := EmulateTraceResponse{
		McBlockSeqno: uint32(mcBlockSeqno),
		Trace:        *trace.Trace,
		Transactions: trace.Transactions,
		Actions:      &actions,
		CodeCells:    codeCellsPointer,
		DataCells:    dataCellsPointer,
		AddressBook:  book,
		Metadata:     metadata,
		RandSeed:     hset["rand_seed"],
		IsIncomplete: depthLimitExceeded,
	}
	return &response, nil
}
