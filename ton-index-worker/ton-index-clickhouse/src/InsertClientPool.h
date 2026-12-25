#pragma once

#include "clickhouse/client.h"

#include <memory>
#include <mutex>
#include <stdexcept>
#include <utility>
#include <vector>

namespace clickhouse_storage {

// One slot per concurrent insert actor. Connect lazily and keep all network
// operations outside the lock. The actor returns its slot before completing.
template<class Client = clickhouse::Client>
class InsertClientPool {
public:
    InsertClientPool(clickhouse::ClientOptions options, std::size_t limit)
        : options_(std::move(options)), available_(limit) {}

    template<class Write>
    void with_client(Write&& write) {
        std::unique_ptr<Client> client;
        {
            std::lock_guard lock(mutex_);
            if (available_.empty()) throw std::logic_error("Too many concurrent ClickHouse inserts");
            client = std::move(available_.back());
            available_.pop_back();
        }
        try {
            if (!client) client = std::make_unique<Client>(options_);
            write(*client);
        } catch (...) {
            // A failed INSERT can leave the connection mid-protocol.
            client.reset();
            release(nullptr);
            throw;
        }
        release(std::move(client));
    }

private:
    void release(std::unique_ptr<Client> client) {
        std::lock_guard lock(mutex_);
        available_.push_back(std::move(client));
    }

    const clickhouse::ClientOptions options_;
    std::mutex mutex_;
    std::vector<std::unique_ptr<Client>> available_;
};

}  // namespace clickhouse_storage
