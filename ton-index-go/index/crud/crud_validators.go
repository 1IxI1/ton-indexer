package crud

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

// Validator rows are heavyweight (embedded sets, complaints with full voter lists), so the
// validators endpoints default to a smaller page than the service-wide default limit.
const validatorsDefaultLimit = 10

// validatorMemberFilter narrows embedded validator/participant lists to the entries matching the
// request's participant filter; nil means the full set is returned.
type validatorMemberFilter struct {
	stakeHolderAddress *string
	adnlAddr           *string
	validatorPubkey    *string
}

func validatorMemberFilterFromRequest(
	stakeHolder *models.AccountAddress,
	adnlAddr *string,
	validatorPubkey *string,
) *validatorMemberFilter {
	if stakeHolder == nil && adnlAddr == nil && validatorPubkey == nil {
		return nil
	}
	filter := validatorMemberFilter{adnlAddr: adnlAddr, validatorPubkey: validatorPubkey}
	if stakeHolder != nil {
		value := string(*stakeHolder)
		filter.stakeHolderAddress = &value
	}
	return &filter
}

func (db *DbClient) QueryValidatorEvents(
	req models.ValidatorEventsRequest,
	utimeReq models.UtimeParams,
	settings models.RequestSettings,
) ([]models.ValidatorEvent, error) {
	events, _, err := db.QueryValidatorEventsPage(req, utimeReq, settings)
	return events, err
}

func (db *DbClient) QueryValidatorEventsPage(
	req models.ValidatorEventsRequest,
	utimeReq models.UtimeParams,
	settings models.RequestSettings,
) ([]models.ValidatorEvent, *string, error) {
	q := newEventQuery(validatorEvents, `SELECT tx_hash, tx_lt, tx_now AS utime, mc_seqno,
		event_type AS type, stake_holder_address, validator_pubkey, adnl_addr,
		election_id, query_id::text, amount::text, reason FROM validator_events`)
	if req.StakeHolderAddress != nil {
		q.filter("stake_holder_address", string(*req.StakeHolderAddress))
	}
	if req.ValidatorPubkey != nil {
		q.filter("validator_pubkey", *req.ValidatorPubkey)
	}
	if req.AdnlAddress != nil {
		q.filter("adnl_addr", *req.AdnlAddress)
	}
	if req.EventType != nil {
		q.filter("event_type", *req.EventType)
	}
	settings.DefaultLimit = validatorsDefaultLimit
	return queryEventPage(db, settings, utimeReq, req.GetLimitParams(), req.Cursor, q,
		func(e *models.ValidatorEvent) eventPosition {
			return eventPosition{&e.Utime, e.TxLt, 0, e.TxHash, e.McSeqno}
		})
}

func (db *DbClient) QueryValidatorElections(
	req models.ValidatorElectionsRequest,
	includeParticipants bool,
	utimeReq models.UtimeParams,
	settings models.RequestSettings,
) ([]models.ValidatorElection, error) {
	ctx, cancelCtx := context.WithTimeout(context.Background(), settings.Timeout)
	defer cancelCtx()

	conn, err := db.Pool.Acquire(ctx)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer conn.Release()

	query := `
		SELECT e.election_id, e.elect_close, e.min_stake::text, e.total_stake::text,
		       participant_stats.total_participants, e.failed, e.finished
		FROM validator_elections e
		LEFT JOIN LATERAL (
			SELECT count(*)::integer AS total_participants
			FROM validator_election_participants p
			WHERE p.election_id = e.election_id
		) participant_stats ON true
		WHERE true
	`
	args := []interface{}{}
	argIdx := 1
	if req.ElectionId != nil {
		query += fmt.Sprintf(" AND e.election_id = $%d", argIdx)
		args = append(args, *req.ElectionId)
		argIdx++
	}
	if req.Finished != nil {
		query += fmt.Sprintf(" AND e.finished = $%d", argIdx)
		args = append(args, *req.Finished)
		argIdx++
	}
	participantFilters := []string{}
	if req.StakeHolderAddress != nil {
		participantFilters = append(participantFilters, fmt.Sprintf(" AND p.stake_holder_address = $%d", argIdx))
		args = append(args, string(*req.StakeHolderAddress))
		argIdx++
	}
	if req.AdnlAddress != nil {
		participantFilters = append(participantFilters, fmt.Sprintf(" AND p.adnl_addr = $%d", argIdx))
		args = append(args, *req.AdnlAddress)
		argIdx++
	}
	if req.ValidatorPubkey != nil {
		participantFilters = append(participantFilters, fmt.Sprintf(" AND p.validator_pubkey = $%d", argIdx))
		args = append(args, *req.ValidatorPubkey)
		argIdx++
	}
	if len(participantFilters) > 0 {
		query += fmt.Sprintf(` AND EXISTS (
			SELECT 1 FROM validator_election_participants p
			WHERE p.election_id = e.election_id%s
		)`, strings.Join(participantFilters, ""))
	}
	query, args, _, err = appendStakingUtimeFilters(query, args, argIdx, "e.election_id", utimeReq)
	if err != nil {
		return nil, err
	}
	sortOrder := "desc"
	if req.Sort != nil {
		sortOrder, err = getSortOrder(*req.Sort)
		if err != nil {
			return nil, err
		}
	}
	query += fmt.Sprintf(" ORDER BY election_id %s", sortOrder)
	limit, err := limitOffsetQueryWithDefault(req.GetLimitParams(), validatorsDefaultLimit, settings)
	if err != nil {
		return nil, err
	}
	query += limit

	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	elections := []models.ValidatorElection{}
	for rows.Next() {
		var election models.ValidatorElection
		if err := rows.Scan(
			&election.ElectionId,
			&election.ElectClose,
			&election.MinStake,
			&election.TotalStake,
			&election.TotalParticipants,
			&election.Failed,
			&election.Finished,
		); err != nil {
			rows.Close()
			return nil, models.IndexError{Code: 500, Message: err.Error()}
		}
		elections = append(elections, election)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	rows.Close()

	if includeParticipants {
		matchFilter := validatorMemberFilterFromRequest(req.StakeHolderAddress, req.AdnlAddress, req.ValidatorPubkey)
		for i := range elections {
			participants, err := db.queryValidatorElectionParticipants(ctx, conn, elections[i].ElectionId, matchFilter)
			if err != nil {
				return nil, err
			}
			elections[i].Participants = participants
		}
	}
	return elections, nil
}

func (db *DbClient) queryValidatorElectionParticipants(
	ctx context.Context,
	conn *pgxpool.Conn,
	electionId int64,
	matchFilter *validatorMemberFilter,
) ([]models.ValidatorElectionParticipant, error) {
	query := `
		SELECT p.validator_pubkey, cycle_member.validator_index, p.stake::text, p.max_factor,
		       p.stake_holder_address, p.adnl_addr
		FROM validator_election_participants p
		LEFT JOIN LATERAL (
			SELECT m.validator_index
			FROM validator_cycles vc
			JOIN validator_cycle_members m
			  ON m.utime_since = vc.utime_since
			 AND m.validator_pubkey = p.validator_pubkey
			WHERE vc.election_id = p.election_id
			ORDER BY vc.utime_since DESC
			LIMIT 1
		) cycle_member ON true
		WHERE p.election_id = $1
	`
	args := []interface{}{electionId}
	argIdx := 2
	if matchFilter != nil {
		if matchFilter.stakeHolderAddress != nil {
			query += fmt.Sprintf(" AND p.stake_holder_address = $%d", argIdx)
			args = append(args, *matchFilter.stakeHolderAddress)
			argIdx++
		}
		if matchFilter.adnlAddr != nil {
			query += fmt.Sprintf(" AND p.adnl_addr = $%d", argIdx)
			args = append(args, *matchFilter.adnlAddr)
			argIdx++
		}
		if matchFilter.validatorPubkey != nil {
			query += fmt.Sprintf(" AND p.validator_pubkey = $%d", argIdx)
			args = append(args, *matchFilter.validatorPubkey)
			argIdx++
		}
	}
	query += " ORDER BY p.stake DESC, p.validator_pubkey"
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer rows.Close()

	participants := []models.ValidatorElectionParticipant{}
	for rows.Next() {
		var participant models.ValidatorElectionParticipant
		var validatorIndex sql.NullInt32
		if err := rows.Scan(
			&participant.ValidatorPubkey,
			&validatorIndex,
			&participant.Stake,
			&participant.MaxFactor,
			&participant.StakeHolderAddress,
			&participant.AdnlAddr,
		); err != nil {
			return nil, models.IndexError{Code: 500, Message: err.Error()}
		}
		if validatorIndex.Valid {
			value := validatorIndex.Int32
			participant.ValidatorIndex = &value
		}
		participants = append(participants, participant)
	}
	if err := rows.Err(); err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	return participants, nil
}

// With a holder filter the full participant primary key identifies at most one row.
const cycleHolderJoin = `
		JOIN validator_election_participants p
		  ON p.election_id = vc.election_id AND p.validator_pubkey = m.validator_pubkey`

// Use the same member predicates to select cycles before LIMIT and to load their details.
func (f *validatorMemberFilter) appendCycleFilters(query string, args []any) (string, []any) {
	if f == nil {
		return query, args
	}
	if f.stakeHolderAddress != nil {
		args = append(args, *f.stakeHolderAddress)
		query += fmt.Sprintf(" AND p.stake_holder_address = $%d", len(args))
	}
	if f.adnlAddr != nil {
		args = append(args, *f.adnlAddr)
		query += fmt.Sprintf(" AND m.adnl_addr = $%d", len(args))
	}
	if f.validatorPubkey != nil {
		args = append(args, *f.validatorPubkey)
		query += fmt.Sprintf(" AND m.validator_pubkey = $%d", len(args))
	}
	return query, args
}

func (db *DbClient) QueryValidatorCycles(
	req models.ValidatorCyclesRequest,
	includeValidators bool,
	utimeReq models.UtimeParams,
	settings models.RequestSettings,
) ([]models.ValidatorCycle, error) {
	ctx, cancelCtx := context.WithTimeout(context.Background(), settings.Timeout)
	defer cancelCtx()

	conn, err := db.Pool.Acquire(ctx)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer conn.Release()

	query := `
		SELECT election_id, utime_since, utime_until, total, main,
		       total_weight::text, total_stake::text,
		       stake_stats.min_stake::text, stake_stats.max_stake::text,
		       validators_elected_for, elections_start_before, elections_end_before,
		       stake_held_for, max_validators, max_main_validators, min_validators,
		       vc.min_stake::text, vc.max_stake::text,
		       min_total_stake::text, max_stake_factor
		FROM validator_cycles vc
		LEFT JOIN LATERAL (
			SELECT
				CASE WHEN count(*) = count(stake) THEN min(stake) END AS min_stake,
				CASE WHEN count(*) = count(stake) THEN max(stake) END AS max_stake
			FROM validator_cycle_members m
			WHERE m.utime_since = vc.utime_since
		) stake_stats ON true
		WHERE true
	`
	args := []any{}
	if req.CycleStart != nil {
		args = append(args, *req.CycleStart)
		query += fmt.Sprintf(" AND utime_since = $%d", len(args))
	}
	if req.ElectionId != nil {
		args = append(args, *req.ElectionId)
		query += fmt.Sprintf(" AND election_id = $%d", len(args))
	}
	matchFilter := validatorMemberFilterFromRequest(req.StakeHolderAddress, req.AdnlAddress, req.ValidatorPubkey)
	if matchFilter != nil {
		query += ` AND EXISTS (SELECT 1 FROM validator_cycle_members m`
		if matchFilter.stakeHolderAddress != nil {
			query += cycleHolderJoin
		}
		query += " WHERE m.utime_since = vc.utime_since"
		query, args = matchFilter.appendCycleFilters(query, args)
		query += ")"
	}
	query, args, _, err = appendStakingUtimeFilters(query, args, len(args)+1, "utime_since", utimeReq)
	if err != nil {
		return nil, err
	}
	sortOrder := "desc"
	if req.Sort != nil {
		sortOrder, err = getSortOrder(*req.Sort)
		if err != nil {
			return nil, err
		}
	}
	query += fmt.Sprintf(" ORDER BY utime_since %s", sortOrder)
	limit, err := limitOffsetQueryWithDefault(req.GetLimitParams(), validatorsDefaultLimit, settings)
	if err != nil {
		return nil, err
	}
	query += limit

	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	cycles := []models.ValidatorCycle{}
	for rows.Next() {
		var cycle models.ValidatorCycle
		var minStake sql.NullString
		var maxStake sql.NullString
		if err := rows.Scan(
			&cycle.ElectionId,
			&cycle.CycleStart,
			&cycle.CycleEnd,
			&cycle.Total,
			&cycle.Main,
			&cycle.TotalWeight,
			&cycle.TotalStake,
			&minStake,
			&maxStake,
			&cycle.ValidatorsElectedFor,
			&cycle.ElectionsStartBefore,
			&cycle.ElectionsEndBefore,
			&cycle.StakeHeldFor,
			&cycle.MaxValidators,
			&cycle.MaxMainValidators,
			&cycle.MinValidators,
			&cycle.MinStakeLimit,
			&cycle.MaxStakeLimit,
			&cycle.MinTotalStake,
			&cycle.MaxStakeFactor,
		); err != nil {
			rows.Close()
			return nil, models.IndexError{Code: 500, Message: err.Error()}
		}
		if minStake.Valid {
			cycle.MinStake = &minStake.String
		}
		if maxStake.Valid {
			cycle.MaxStake = &maxStake.String
		}
		cycles = append(cycles, cycle)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	rows.Close()

	if includeValidators && len(cycles) > 0 {
		if err := db.loadValidatorCycleDetails(ctx, conn, cycles, matchFilter); err != nil {
			return nil, err
		}
	}
	return cycles, nil
}

type cycleValidatorKey struct {
	cycleStart int64
	pubkey     models.HexHash
}

func (db *DbClient) loadValidatorCycleDetails(
	ctx context.Context,
	conn *pgxpool.Conn,
	cycles []models.ValidatorCycle,
	matchFilter *validatorMemberFilter,
) error {
	starts := make([]int64, len(cycles))
	byStart := make(map[int64]*models.ValidatorCycle, len(cycles))
	for i := range cycles {
		starts[i] = cycles[i].CycleStart
		byStart[starts[i]] = &cycles[i]
	}
	complaints, err := db.queryValidatorCycleComplaints(ctx, conn, starts)
	if err != nil {
		return err
	}

	query := `
		SELECT m.utime_since, m.validator_index, m.validator_pubkey,
		       m.adnl_addr, m.weight::text,
		       p.stake_holder_address::text, p.max_factor,
		       m.stake::text AS stake
		FROM validator_cycle_members m
		JOIN validator_cycles vc ON vc.utime_since = m.utime_since`
	if matchFilter != nil && matchFilter.stakeHolderAddress != nil {
		query += cycleHolderJoin
	} else {
		query += `
			LEFT JOIN LATERAL (
				SELECT stake_holder_address, max_factor
				FROM validator_election_participants p
				WHERE p.election_id = vc.election_id
				  AND p.validator_pubkey = m.validator_pubkey
				ORDER BY source_mc_seqno DESC
				LIMIT 1
			) p ON true`
	}
	query += " WHERE m.utime_since = ANY($1::bigint[])"
	query, args := matchFilter.appendCycleFilters(query, []any{starts})
	query += " ORDER BY m.utime_since, m.validator_index"
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return models.IndexError{Code: 500, Message: err.Error()}
	}
	defer rows.Close()

	for rows.Next() {
		var start int64
		var validator models.ValidatorCycleValidator
		var stakeHolderAddress sql.NullString
		var stake sql.NullString
		if err := rows.Scan(
			&start,
			&validator.ValidatorIndex,
			&validator.ValidatorPubkey,
			&validator.AdnlAddr,
			&validator.Weight,
			&stakeHolderAddress,
			&validator.MaxFactor,
			&stake,
		); err != nil {
			return models.IndexError{Code: 500, Message: err.Error()}
		}
		if stakeHolderAddress.Valid {
			addr := models.AccountAddress(stakeHolderAddress.String)
			validator.StakeHolderAddress = &addr
		}
		if stake.Valid {
			value := stake.String
			validator.Stake = &value
		}
		validator.Complaints = complaints[cycleValidatorKey{start, validator.ValidatorPubkey}]
		if validator.Complaints == nil {
			validator.Complaints = []models.ValidatorComplaint{}
		}
		cycle := byStart[start]
		cycle.Validators = append(cycle.Validators, validator)
	}
	if err := rows.Err(); err != nil {
		return models.IndexError{Code: 500, Message: err.Error()}
	}
	return nil
}

const validatorComplaintsQuery = `
		SELECT vc.utime_since, c.election_id, c.complaint_hash,
		       c.validator_pubkey,
		       c.adnl_addr,
		       p.stake_holder_address::text, c.description_boc, c.created_at, c.severity,
		       c.reward_address, c.paid::text, c.suggested_fine::text,
		       c.suggested_fine_part, c.voted_validators, c.vset_id, c.weight_remaining,
		       c.approved_percent, c.is_passed
		FROM validator_complaints c
		JOIN validator_cycles vc ON vc.election_id = c.election_id
		LEFT JOIN LATERAL (
			SELECT stake_holder_address
			FROM validator_election_participants p
			WHERE p.election_id = c.election_id
			  AND p.validator_pubkey = c.validator_pubkey
			ORDER BY source_mc_seqno DESC
			LIMIT 1
		) p ON true`

func (db *DbClient) queryValidatorCycleComplaints(
	ctx context.Context,
	conn *pgxpool.Conn,
	starts []int64,
) (map[cycleValidatorKey][]models.ValidatorComplaint, error) {
	rows, err := conn.Query(ctx, validatorComplaintsQuery+`
		WHERE vc.utime_since = ANY($1::bigint[])
		ORDER BY vc.utime_since, c.created_at DESC, c.complaint_hash
	`, starts)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer rows.Close()

	complaints := map[cycleValidatorKey][]models.ValidatorComplaint{}
	for rows.Next() {
		complaint, err := scanValidatorComplaint(rows)
		if err != nil {
			return nil, err
		}
		key := cycleValidatorKey{complaint.CycleStart, complaint.ValidatorPubkey}
		complaints[key] = append(complaints[key], complaint)
	}
	if err := rows.Err(); err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	return complaints, nil
}

func (db *DbClient) QueryValidatorComplaints(
	req models.ValidatorComplaintsRequest,
	utimeReq models.UtimeParams,
	settings models.RequestSettings,
) ([]models.ValidatorComplaint, error) {
	ctx, cancelCtx := context.WithTimeout(context.Background(), settings.Timeout)
	defer cancelCtx()

	conn, err := db.Pool.Acquire(ctx)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer conn.Release()

	query := validatorComplaintsQuery + `
		WHERE true
	`
	args := []interface{}{}
	argIdx := 1
	if req.CycleStart != nil {
		query += fmt.Sprintf(" AND vc.utime_since = $%d", argIdx)
		args = append(args, *req.CycleStart)
		argIdx++
	}
	if req.ElectionId != nil {
		query += fmt.Sprintf(" AND c.election_id = $%d", argIdx)
		args = append(args, *req.ElectionId)
		argIdx++
	}
	if req.ValidatorPubkey != nil {
		query += fmt.Sprintf(" AND c.validator_pubkey = $%d", argIdx)
		args = append(args, *req.ValidatorPubkey)
		argIdx++
	}
	if req.StakeHolderAddress != nil {
		query += fmt.Sprintf(` AND EXISTS (
			SELECT 1 FROM validator_election_participants fp
			WHERE fp.election_id = c.election_id
			  AND fp.validator_pubkey = c.validator_pubkey
			  AND fp.stake_holder_address = $%d
		)`, argIdx)
		args = append(args, string(*req.StakeHolderAddress))
		argIdx++
	}
	if req.AdnlAddress != nil {
		query += fmt.Sprintf(" AND c.adnl_addr = $%d", argIdx)
		args = append(args, *req.AdnlAddress)
		argIdx++
	}
	query, args, _, err = appendStakingUtimeFilters(query, args, argIdx, "c.created_at", utimeReq)
	if err != nil {
		return nil, err
	}
	sortOrder := "desc"
	if req.Sort != nil {
		sortOrder, err = getSortOrder(*req.Sort)
		if err != nil {
			return nil, err
		}
	}
	query += fmt.Sprintf(" ORDER BY c.created_at %s, c.complaint_hash", sortOrder)
	limit, err := limitOffsetQueryWithDefault(req.GetLimitParams(), validatorsDefaultLimit, settings)
	if err != nil {
		return nil, err
	}
	query += limit

	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer rows.Close()

	complaints := []models.ValidatorComplaint{}
	for rows.Next() {
		complaint, err := scanValidatorComplaint(rows)
		if err != nil {
			return nil, err
		}
		complaints = append(complaints, complaint)
	}
	if err := rows.Err(); err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	return complaints, nil
}

func scanValidatorComplaint(rows pgx.Rows) (models.ValidatorComplaint, error) {
	var complaint models.ValidatorComplaint
	var votedRaw []byte
	var stakeHolderAddress sql.NullString
	if err := rows.Scan(
		&complaint.CycleStart,
		&complaint.ElectionId,
		&complaint.ComplaintHash,
		&complaint.ValidatorPubkey,
		&complaint.AdnlAddr,
		&stakeHolderAddress,
		&complaint.DescriptionBoc,
		&complaint.CreatedAt,
		&complaint.Severity,
		&complaint.RewardAddress,
		&complaint.Paid,
		&complaint.SuggestedFine,
		&complaint.SuggestedFinePart,
		&votedRaw,
		&complaint.VsetId,
		&complaint.WeightRemaining,
		&complaint.ApprovedPercent,
		&complaint.IsPassed,
	); err != nil {
		return complaint, models.IndexError{Code: 500, Message: err.Error()}
	}
	if len(votedRaw) == 0 {
		votedRaw = []byte("[]")
	}
	if stakeHolderAddress.Valid {
		addr := models.AccountAddress(stakeHolderAddress.String)
		complaint.StakeHolderAddress = &addr
	}
	if err := json.Unmarshal(votedRaw, &complaint.VotedValidators); err != nil {
		return complaint, models.IndexError{Code: 500, Message: err.Error()}
	}
	return complaint, nil
}
