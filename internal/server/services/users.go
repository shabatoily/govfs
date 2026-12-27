package services

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"

	badgerdb "github.com/dgraph-io/badger/v4"
	"github.com/goccy/go-json"
	"github.com/shabatoily/govfs/internal/types"
	"golang.org/x/crypto/bcrypt"
)

var (
	ErrNotFound        = errors.New("user not found")
	ErrAlreadyExists   = errors.New("username already exists")
	ErrInvalidRole     = errors.New("invalid role")
	ErrInvalidPassword = errors.New("invalid credentials")
	ErrLastAdmin       = errors.New("last active admin cannot be changed")
)

var (
	userPrefix     = []byte("user:")
	usernamePrefix = []byte("username:")
	eventPrefix    = []byte("event:")
)

type User struct {
	ID             uuid.UUID  `json:"id"`
	Username       string     `json:"username"`
	SessionVersion uint64     `json:"sessionVersion"`
	PasswordHash   []byte     `json:"passwordHash"`
	Role           types.Role `json:"role"`
	Disabled       bool       `json:"disabled"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`
}

type UserUpdate struct {
	Role     *types.Role
	Disabled *bool
	Password string
}

type UserEvent struct {
	DriveID   string    `json:"driveId,omitempty"`
	ID        uuid.UUID `json:"id"`
	UserID    uuid.UUID `json:"userId"`
	Username  string    `json:"username"`
	Action    string    `json:"action"`
	Status    int       `json:"status"`
	CreatedAt time.Time `json:"createdAt"`
}

type UserStore struct {
	Drives DriveStore
	db     *badgerdb.DB
}

func (s *UserStore) Close() error {
	return s.db.Close()
}

func (s *UserStore) Create(username, password string, role types.Role) (User, error) {
	username = normalizeUsername(username)
	if username == "" || password == "" {
		return User{}, ErrInvalidPassword
	}
	if !role.Valid() {
		return User{}, ErrInvalidRole
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return User{}, err
	}
	now := time.Now().UTC()
	user := User{ID: uuid.NewV4(), Username: username, PasswordHash: hash, Role: role, CreatedAt: now, UpdatedAt: now}
	// 기본 드라이브를 준비한 뒤 사용자와 함께 등록한다.
	drive, cleanup, err := s.Drives.prepare(user.ID, "내 드라이브", s.Drives.cfg.DefaultDriver)
	if err != nil {
		return User{}, err
	}
	err = s.db.Update(func(txn *badgerdb.Txn) error {
		if _, getErr := txn.Get(usernameKey(username)); getErr == nil {
			return ErrAlreadyExists
		} else if !errors.Is(getErr, badgerdb.ErrKeyNotFound) {
			return getErr
		}
		data, marshalErr := json.Marshal(user)
		if marshalErr != nil {
			return marshalErr
		}
		if setErr := txn.Set(userKey(user.ID), data); setErr != nil {
			return setErr
		}
		if err := txn.Set(usernameKey(username), user.ID[:]); err != nil {
			return err
		}
		return completeDriveCreate(txn, drive, true)
	})
	if err != nil {
		return User{}, errors.Join(err, cleanup())
	}
	return user, nil
}

func (s *UserStore) Authenticate(username, password string) (User, error) {
	user, err := s.ByUsername(username)
	if err != nil || user.Disabled || bcrypt.CompareHashAndPassword(user.PasswordHash, []byte(password)) != nil {
		return User{}, ErrInvalidPassword
	}
	return user, nil
}

func (s *UserStore) ByID(id uuid.UUID) (User, error) {
	var user User
	err := s.db.View(func(txn *badgerdb.Txn) error {
		var err error
		user, err = readUser(txn, id)
		return err
	})
	return user, err
}

func readUser(txn *badgerdb.Txn, id uuid.UUID) (User, error) {
	var user User
	item, err := txn.Get(userKey(id))
	if errors.Is(err, badgerdb.ErrKeyNotFound) {
		return user, ErrNotFound
	}
	if err != nil {
		return user, err
	}
	err = item.Value(func(data []byte) error { return json.Unmarshal(data, &user) })
	return user, err
}

func (s *UserStore) ByUsername(username string) (User, error) {
	var user User
	err := s.db.View(func(txn *badgerdb.Txn) error {
		item, getErr := txn.Get(usernameKey(normalizeUsername(username)))
		if errors.Is(getErr, badgerdb.ErrKeyNotFound) {
			return ErrNotFound
		}
		if getErr != nil {
			return getErr
		}
		var id uuid.UUID
		if err := item.Value(func(data []byte) error {
			if len(data) != len(id) {
				return fmt.Errorf("invalid user id length: %d", len(data))
			}
			copy(id[:], data)
			return nil
		}); err != nil {
			return err
		}
		var err error
		user, err = readUser(txn, id)
		return err
	})
	return user, err
}

func (s *UserStore) List() ([]User, error) {
	users := make([]User, 0)
	err := s.db.View(func(txn *badgerdb.Txn) error {
		it := txn.NewIterator(badgerdb.DefaultIteratorOptions)
		defer it.Close()
		for it.Seek(userPrefix); it.ValidForPrefix(userPrefix); it.Next() {
			if err := it.Item().Value(func(data []byte) error {
				var user User
				if unmarshalErr := json.Unmarshal(data, &user); unmarshalErr != nil {
					return unmarshalErr
				}
				users = append(users, user)
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return users, err
}

func (s *UserStore) RecordEvent(user User, action string, status int, drives ...string) error {
	event := UserEvent{
		ID:        uuid.NewV4(),
		UserID:    user.ID,
		Username:  user.Username,
		Action:    action,
		Status:    status,
		CreatedAt: time.Now().UTC(),
	}
	if len(drives) > 0 {
		event.DriveID = drives[0]
	}
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	key := fmt.Appendf(append([]byte(nil), eventPrefix...), "%020d:%s", event.CreatedAt.UnixNano(), event.ID)
	return s.db.Update(func(txn *badgerdb.Txn) error { return txn.Set(key, data) })
}

func (s *UserStore) ListEvents(page, pageSize int, userID *uuid.UUID) ([]UserEvent, int, error) {
	events := make([]UserEvent, 0, pageSize)
	total := 0
	start := (page - 1) * pageSize
	opts := badgerdb.DefaultIteratorOptions
	opts.Reverse = true
	opts.Prefix = eventPrefix
	opts.PrefetchValues = userID != nil
	// ponytail: 전체 개수 계산을 위해 순회합니다. 이벤트가 커지면 cursor와 별도 count key로 교체합니다.
	err := s.db.View(func(txn *badgerdb.Txn) error {
		it := txn.NewIterator(opts)
		defer it.Close()
		seek := append(append([]byte(nil), eventPrefix...), 0xff)
		for it.Seek(seek); it.ValidForPrefix(eventPrefix); it.Next() {
			if userID == nil && (total < start || len(events) == pageSize) {
				total++
				continue
			}
			if err := it.Item().Value(func(data []byte) error {
				var event UserEvent
				if err := json.Unmarshal(data, &event); err != nil {
					return err
				}
				if userID != nil && event.UserID != *userID {
					return nil
				}
				if total >= start && len(events) < pageSize {
					events = append(events, event)
				}
				total++
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return events, total, err
}

func (s *UserStore) ClearEvents(userID uuid.UUID) (int, error) {
	deleted := 0
	err := s.db.Update(func(txn *badgerdb.Txn) error {
		opts := badgerdb.DefaultIteratorOptions
		opts.Prefix = eventPrefix
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Seek(eventPrefix); it.ValidForPrefix(eventPrefix); it.Next() {
			if err := it.Item().Value(func(data []byte) error {
				var event UserEvent
				if err := json.Unmarshal(data, &event); err != nil {
					return err
				}
				if event.UserID == userID {
					if err := txn.Delete(it.Item().KeyCopy(nil)); err != nil {
						return err
					}
					deleted++
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, err
}

func (s *UserStore) Stats() (types.StorageStatRes, int, error) {
	var stats types.StorageStatRes
	users := 0
	opts := badgerdb.DefaultIteratorOptions
	opts.PrefetchValues = false
	err := s.db.View(func(txn *badgerdb.Txn) error {
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			item := it.Item()
			stats.Items++
			stats.Size += int64(len(item.Key())) + item.ValueSize()
			if bytes.HasPrefix(item.Key(), userPrefix) {
				users++
			}
		}
		return nil
	})
	return stats, users, err
}

func (s *UserStore) ListSystemEntries(page, pageSize int) ([]types.SystemEntryRes, int, error) {
	entries := make([]types.SystemEntryRes, 0, pageSize)
	total := 0
	start := (page - 1) * pageSize
	opts := badgerdb.DefaultIteratorOptions
	opts.PrefetchValues = false
	err := s.db.View(func(txn *badgerdb.Txn) error {
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			if total >= start && len(entries) < pageSize {
				entry, err := systemEntry(it.Item())
				if err != nil {
					return err
				}
				entries = append(entries, entry)
			}
			total++
		}
		return nil
	})
	return entries, total, err
}

func systemEntry(item *badgerdb.Item) (types.SystemEntryRes, error) {
	key := item.Key()
	entry := types.SystemEntryRes{Key: hex.EncodeToString(key), Kind: "unknown", Value: "<redacted>"}
	if !bytes.HasPrefix(key, userPrefix) && !bytes.HasPrefix(key, usernamePrefix) && !bytes.HasPrefix(key, eventPrefix) {
		return entry, nil
	}
	err := item.Value(func(data []byte) error {
		switch {
		case bytes.HasPrefix(key, userPrefix):
			var user User
			if err := json.Unmarshal(data, &user); err != nil {
				return err
			}
			entry.Key = "user:" + user.ID.String()
			entry.Kind = "user"
			entry.Value = types.UserRes{
				ID: user.ID, Username: user.Username, Role: user.Role, Disabled: user.Disabled,
				CreatedAt: user.CreatedAt, UpdatedAt: user.UpdatedAt,
			}
		case bytes.HasPrefix(key, usernamePrefix):
			if len(data) != len(uuid.Nil()) {
				return fmt.Errorf("invalid UUID (got %d bytes)", len(data))
			}
			id := uuid.UUID(data)
			entry.Key = string(key)
			entry.Kind = "username-index"
			entry.Value = id.String()
		case bytes.HasPrefix(key, eventPrefix):
			var event UserEvent
			if err := json.Unmarshal(data, &event); err != nil {
				return err
			}
			entry.Key = string(key)
			entry.Kind = "event"
			entry.Value = types.UserEventRes(event)
		}
		return nil
	})
	return entry, err
}

func (s *UserStore) Update(id uuid.UUID, update UserUpdate) (User, error) {
	if update.Role != nil && !update.Role.Valid() {
		return User{}, ErrInvalidRole
	}
	var hash []byte
	var err error
	if update.Password != "" {
		hash, err = bcrypt.GenerateFromPassword([]byte(update.Password), bcrypt.DefaultCost)
		if err != nil {
			return User{}, err
		}
	}
	var user User
	err = s.db.Update(func(txn *badgerdb.Txn) error {
		item, getErr := txn.Get(userKey(id))
		if errors.Is(getErr, badgerdb.ErrKeyNotFound) {
			return ErrNotFound
		}
		if getErr != nil {
			return getErr
		}
		if valueErr := item.Value(func(data []byte) error { return json.Unmarshal(data, &user) }); valueErr != nil {
			return valueErr
		}
		disabled, role := user.Disabled, user.Role
		if update.Disabled != nil {
			disabled = *update.Disabled
		}
		if update.Role != nil {
			role = *update.Role
		}
		if user.Role == types.RoleAdmin && !user.Disabled && (role != types.RoleAdmin || disabled) {
			count, countErr := activeAdminCount(txn)
			if countErr != nil {
				return countErr
			}
			if count == 1 {
				return ErrLastAdmin
			}
		}
		user.Role, user.Disabled = role, disabled
		if hash != nil {
			user.PasswordHash = hash
			user.SessionVersion++
		}
		user.UpdatedAt = time.Now().UTC()
		data, marshalErr := json.Marshal(user)
		if marshalErr != nil {
			return marshalErr
		}
		return txn.Set(userKey(id), data)
	})
	return user, err
}

func activeAdminCount(txn *badgerdb.Txn) (int, error) {
	count := 0
	it := txn.NewIterator(badgerdb.DefaultIteratorOptions)
	defer it.Close()
	for it.Seek(userPrefix); it.ValidForPrefix(userPrefix); it.Next() {
		if err := it.Item().Value(func(data []byte) error {
			var user User
			if err := json.Unmarshal(data, &user); err != nil {
				return err
			}
			if user.Role == types.RoleAdmin && !user.Disabled {
				count++
			}
			return nil
		}); err != nil {
			return 0, err
		}
	}
	return count, nil
}

func normalizeUsername(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

func userKey(id uuid.UUID) []byte {
	return append(append([]byte(nil), userPrefix...), id[:]...)
}

func usernameKey(username string) []byte {
	return append(append([]byte(nil), usernamePrefix...), username...)
}
