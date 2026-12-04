package store

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"

	"github.com/berops/claudie/api/manifest"
	"github.com/berops/claudie/internal/hash"
	"go.mongodb.org/mongo-driver/v2/bson"
)

var _ Store = (*InMemoryStore)(nil)

// InMemoryStore keeps copies of the configs, so that, as with a database, changes to a returned
// config are only persisted by [InMemoryStore.UpdateConfig], which refuses dirty writes.
type InMemoryStore struct {
	mu sync.Mutex
	db map[string][]byte
}

func NewInMemoryStore() *InMemoryStore {
	return &InMemoryStore{db: make(map[string][]byte)}
}

func (i *InMemoryStore) Close() error { return nil }

func (i *InMemoryStore) HealthCheck() error { return nil }

func (i *InMemoryStore) CreateConfig(_ context.Context, config *Config) error {
	i.mu.Lock()
	defer i.mu.Unlock()

	if _, exists := i.db[config.Name]; exists {
		return fmt.Errorf("config %q already exists", config.Name)
	}

	config.Version = 0
	config.Manifest.State = manifest.Pending.String()
	return i.store(config)
}

func (i *InMemoryStore) UpdateConfig(_ context.Context, config *Config) error {
	i.mu.Lock()
	defer i.mu.Unlock()

	existing, err := i.load(config.Name)
	if err != nil || existing.Version != config.Version {
		return ErrNotFoundOrDirty
	}

	config.Version += 1
	return i.store(config)
}

func (i *InMemoryStore) GetConfig(_ context.Context, name string) (*Config, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.load(name)
}

func (i *InMemoryStore) ListConfigs(_ context.Context, filter *ListFilter) ([]*Config, error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	names := make([]string, 0, len(i.db))
	for name := range i.db {
		names = append(names, name)
	}
	sort.Strings(names)

	var out []*Config
	for _, name := range names {
		cfg, err := i.load(name)
		if err != nil {
			return nil, err
		}
		if filter != nil && !slices.Contains(filter.ManifestState, cfg.Manifest.State) {
			continue
		}
		out = append(out, cfg)
	}
	return out, nil
}

func (i *InMemoryStore) DeleteConfig(_ context.Context, name string, version uint64) error {
	i.mu.Lock()
	defer i.mu.Unlock()

	if cfg, err := i.load(name); err != nil || cfg.Version != version {
		return ErrNotFoundOrDirty
	}
	delete(i.db, name)
	return nil
}

func (i *InMemoryStore) MarkForDeletion(_ context.Context, name string, version uint64) error {
	i.mu.Lock()
	defer i.mu.Unlock()

	cfg, err := i.load(name)
	if err != nil || cfg.Version != version {
		return ErrNotFoundOrDirty
	}

	cfg.Manifest.Raw = ""
	cfg.Manifest.Checksum = nil
	cfg.Manifest.LastAppliedChecksum = hash.Digest("delete")
	cfg.Version += 1

	return i.store(cfg)
}

func (i *InMemoryStore) load(name string) (*Config, error) {
	b, exists := i.db[name]
	if !exists {
		return nil, ErrNotFoundOrDirty
	}
	cfg := new(Config)
	if err := bson.Unmarshal(b, cfg); err != nil {
		return nil, fmt.Errorf("failed to decode config %q: %w", name, err)
	}
	return cfg, nil
}

func (i *InMemoryStore) store(cfg *Config) error {
	b, err := bson.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("failed to encode config %q: %w", cfg.Name, err)
	}
	i.db[cfg.Name] = b
	return nil
}
