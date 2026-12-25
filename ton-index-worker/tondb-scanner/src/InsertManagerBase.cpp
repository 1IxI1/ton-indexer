#include "td/utils/StringBuilder.h"
#include "InsertManagerBase.h"
#include <algorithm>

namespace {

enum class BatchFill { Partial, Full, OverLimit };

BatchFill batch_fill(const QueueState& size, const QueueState& limits) {
    auto check = [](std::int32_t count, std::int32_t limit) {
        if (limit <= 0 || count < limit) {
            return BatchFill::Partial;
        }
        return count == limit ? BatchFill::Full : BatchFill::OverLimit;
    };
    // Exceeding one limit takes precedence over exactly meeting another.
    return std::max({check(size.mc_blocks_, limits.mc_blocks_), check(size.blocks_, limits.blocks_),
                     check(size.txs_, limits.txs_), check(size.msgs_, limits.msgs_),
                     check(size.traces_, limits.traces_)});
}

}  // namespace

QueueState InsertTaskStruct::get_queue_state() {
    QueueState status = {1, static_cast<std::int32_t>(parsed_block_->blocks_.size()), 0, 0, static_cast<std::int32_t>(parsed_block_->traces_.size())};
    for(const auto& blk : parsed_block_->blocks_) {
        status.txs_ += blk.transactions.size();
        for(const auto& tx : blk.transactions) {
            status.msgs_ += tx.out_msgs.size() + (tx.in_msg ? 1 : 0);
        }
    }
    return status;
}


void InsertManagerBase::start_up() {
    LOG(INFO) << "InsertManagerBase::start_up called";
    alarm_timestamp() = td::Timestamp::in(1.0);
}

void InsertManagerBase::alarm() {
    alarm_timestamp() = td::Timestamp::in(1.0);
    schedule_next_insert_batches(false);
}

void InsertManagerBase::print_info() {
  LOG(INFO) << "Insert manager(parallel=" << max_parallel_insert_actors_
            << ", max_batch_mc_blocks=" << batch_size_.mc_blocks_
            << ", max_batch_blocks=" << batch_size_.blocks_
            << ", max_batch_txs=" << batch_size_.txs_
            << ", max_batch_msgs=" << batch_size_.msgs_
            << ", max_batch_traces=" << batch_size_.traces_
            << ")";
}


void InsertManagerBase::insert(std::uint32_t mc_seqno, ParsedBlockPtr block_ds, bool force, td::Promise<QueueState> queued_promise,
                               td::Promise<InsertManagerInterface::InsertResult> inserted_promise) {
    auto task = InsertTaskStruct{mc_seqno, std::move(block_ds), std::move(inserted_promise)};
    const auto status_delta = task.get_queue_state();
    insert_queue_.push({std::move(task), status_delta});
    queue_state_ += status_delta;
    queued_promise.set_result(queue_state_);

    schedule_next_insert_batches(!force);
}


void InsertManagerBase::get_insert_queue_state(td::Promise<QueueState> promise) {
    promise.set_result(queue_state_);
}


void InsertManagerBase::schedule_next_insert_batches(bool full_batches_only) {
    if (!full_batches_only) {
        flush_remaining_ = insert_queue_.size();
    }
    while (!insert_queue_.empty() && parallel_insert_actors_ < max_parallel_insert_actors_) {
        if (flush_remaining_ == 0 && batch_fill(queue_state_, batch_size_) == BatchFill::Partial) {
            break;
        }

        std::vector<InsertTaskStruct> batch;
        QueueState batch_state;
        while (!insert_queue_.empty()) {
            auto& next = insert_queue_.front();
            const auto candidate = batch_state + next.size;
            const auto fill = batch_fill(candidate, batch_size_);
            // A single oversized block cannot be split. Always let it make progress alone.
            if (fill == BatchFill::OverLimit && !batch.empty()) {
                break;
            }
            batch_state = candidate;
            batch.push_back(std::move(next.task));
            insert_queue_.pop();
            if (fill != BatchFill::Partial) {
                break;
            }
        }
        queue_state_ -= batch_state;
        flush_remaining_ -= std::min(flush_remaining_, batch.size());
        auto P = td::PromiseCreator::lambda([SelfId = actor_id(this)](td::Result<InsertManagerInterface::InsertResult> R){
            if(R.is_error()) {
                LOG(ERROR) << "Failed to insert batch: " << R.move_as_error();
            }
            td::actor::send_closure(SelfId, &InsertManagerBase::insert_batch_finished);
        });

        ++parallel_insert_actors_;
        LOG(INFO) << "Inserting batch[mb=" << batch_state.mc_blocks_
                  << ", b=" << batch_state.blocks_
                  << ", txs=" << batch_state.txs_
                  << ", msgs=" << batch_state.msgs_
                  << ", traces=" << batch_state.traces_ << "]";
        create_insert_actor(std::move(batch), std::move(P));
    }
}

void InsertManagerBase::insert_batch_finished() {
    --parallel_insert_actors_;
    schedule_next_insert_batches(true);
}
