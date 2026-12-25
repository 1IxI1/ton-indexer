#pragma once

#include <algorithm>
#include <cstddef>
#include <iterator>
#include <memory>
#include <utility>
#include <vector>

// Sorted, copy-on-write storage for the two maps in a trace snapshot. Traces
// have a small node limit, so a flat directory of pages suffices. A write
// copies page pointers and the affected page's pointers, never untouched
// transactions, child lists or index keys. Snapshots have no parent chain.
template <class Key, class Value>
class TraceStateMap {
    using Entry = std::pair<Key, Value>;
    using Page = std::vector<std::shared_ptr<const Entry>>;
    static constexpr std::size_t kPageSize = 64;

    struct Directory {
        std::vector<std::shared_ptr<Page>> pages;
        std::size_t size{0};
    };
    std::shared_ptr<Directory> directory_;

    std::size_t page_for(const Key& key) const {
        const auto& pages = directory_->pages;
        auto it = std::lower_bound(pages.begin(), pages.end(), key,
                                   [](const auto& page, const Key& key) { return page->back()->first < key; });
        return it == pages.end() ? pages.size() - 1 : it - pages.begin();
    }

    static auto position(const Page& page, const Key& key) {
        return std::lower_bound(page.begin(), page.end(), key,
                                [](const auto& entry, const Key& key) { return entry->first < key; });
    }

    Page& writable_page(std::size_t index) {
        if (directory_.use_count() > 1) {
            directory_ = std::make_shared<Directory>(*directory_);
        }
        auto& page = directory_->pages[index];
        if (page.use_count() > 1) {
            page = std::make_shared<Page>(*page);
        }
        return *page;
    }

public:
    class const_iterator {
        const Directory* directory_{nullptr};
        std::size_t page_{0};
        std::size_t offset_{0};

    public:
        using iterator_category = std::forward_iterator_tag;
        using difference_type = std::ptrdiff_t;
        using value_type = Entry;
        using pointer = const Entry*;
        using reference = const Entry&;

        const_iterator() = default;
        const_iterator(const Directory* directory, std::size_t page) : directory_(directory), page_(page) {}
        bool operator==(const const_iterator&) const = default;
        reference operator*() const { return *(*directory_->pages[page_])[offset_]; }
        pointer operator->() const { return &**this; }
        const_iterator& operator++() {
            if (++offset_ == directory_->pages[page_]->size()) {
                ++page_;
                offset_ = 0;
            }
            return *this;
        }
        const_iterator operator++(int) {
            auto previous = *this;
            ++*this;
            return previous;
        }
    };

    const_iterator begin() const { return {directory_.get(), 0}; }
    const_iterator end() const { return {directory_.get(), directory_ ? directory_->pages.size() : 0}; }
    std::size_t size() const { return directory_ ? directory_->size : 0; }
    bool empty() const { return size() == 0; }
    bool operator==(const TraceStateMap& other) const {
        return directory_ == other.directory_ ||
               (size() == other.size() && std::equal(begin(), end(), other.begin()));
    }

    const Value* find(const Key& key) const {
        if (empty()) return nullptr;
        const auto& page = *directory_->pages[page_for(key)];
        auto it = position(page, key);
        return it != page.end() && (*it)->first == key ? &(*it)->second : nullptr;
    }

    void set(const Key& key, Value value) {
        auto entry = std::make_shared<const Entry>(key, std::move(value));
        if (empty()) {
            directory_ = std::make_shared<Directory>();
            directory_->pages.push_back(std::make_shared<Page>());
            directory_->pages.front()->push_back(std::move(entry));
            directory_->size = 1;
            return;
        }
        const auto index = page_for(key);
        auto& page = writable_page(index);
        auto it = position(page, key);
        if (it != page.end() && (*it)->first == key) {
            page[it - page.cbegin()] = std::move(entry);
            return;
        }
        page.insert(it, std::move(entry));
        ++directory_->size;
        if (page.size() > kPageSize) {
            auto middle = page.begin() + kPageSize / 2;
            auto right = std::make_shared<Page>(middle, page.end());
            directory_->pages.insert(directory_->pages.begin() + index + 1, std::move(right));
            page.erase(middle, page.end());
        }
    }

    void erase(const Key& key) {
        if (empty()) return;
        const auto index = page_for(key);
        auto& page = writable_page(index);
        auto it = position(page, key);
        if (it == page.end() || (*it)->first != key) return;
        page.erase(it);
        --directory_->size;
        if (page.empty()) {
            directory_->pages.erase(directory_->pages.begin() + index);
        }
    }
};
