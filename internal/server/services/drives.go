package services

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/gofiber/fiber/v3/log"
	vfs "github.com/shabatoily/govfs"
	"github.com/shabatoily/govfs/internal/types"
	driverbadger "github.com/shabatoily/govfs/pkg/drivers/badger"
)

// DriveManagerConfig는 사용자 드라이브의 생성과 수명주기를 설정합니다.
type DriveManagerConfig struct {
	Catalog     *DriveStore
	Resolve     func(uuid.UUID) (Drive, error)
	Open        func(Drive) (vfs.VFS, error)
	IdleTimeout time.Duration
}

type driveEntry struct {
	mutations      *sync.Mutex
	closed         chan error
	owner          uuid.UUID
	driver         string
	drive          vfs.VFS
	lastUsed       time.Time
	users          int
	closeRequested bool
}

type DriveManager struct {
	catalog     *DriveStore
	deleting    map[uuid.UUID]uuid.UUID
	resolve     func(uuid.UUID) (Drive, error)
	open        func(Drive) (vfs.VFS, error)
	drives      map[uuid.UUID]driveEntry
	idleTimeout time.Duration
	stop        chan struct{}
	stopOnce    sync.Once
	wg          sync.WaitGroup
	mu          sync.Mutex
	closed      bool
	active      int
	drained     chan struct{}
	transfers   *driveTransferJournal
	quotaLocks  map[uuid.UUID]*sync.Mutex
}

func NewDriveManager(config DriveManagerConfig) *DriveManager {
	if config.Catalog != nil {
		config.Resolve = config.Catalog.Default
		config.Open = config.Catalog.Open
	}
	m := &DriveManager{
		catalog:     config.Catalog,
		deleting:    make(map[uuid.UUID]uuid.UUID),
		resolve:     config.Resolve,
		open:        config.Open,
		drives:      make(map[uuid.UUID]driveEntry),
		idleTimeout: config.IdleTimeout,
		stop:        make(chan struct{}),
		drained:     make(chan struct{}),
		quotaLocks:  make(map[uuid.UUID]*sync.Mutex),
	}
	if config.Catalog != nil {
		m.transfers = newDriveTransferJournal(config.Catalog.db)
	}
	close(m.drained)
	if config.IdleTimeout > 0 {
		m.wg.Add(1)
		go m.gc()
	}
	return m
}

func (m *DriveManager) Drive(userID uuid.UUID) (vfs.VFS, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, err := m.resolveLocked(userID, uuid.Nil())
	if err != nil {
		return nil, err
	}
	return m.driveLocked(d)
}

func (m *DriveManager) resolveLocked(owner, id uuid.UUID) (Drive, error) {
	if m.closed {
		return Drive{}, os.ErrClosed
	}
	if m.resolve == nil || m.open == nil {
		return Drive{}, errors.New("drive catalog is not configured")
	}
	if id != uuid.Nil() {
		if m.catalog == nil {
			return Drive{}, ErrNotFound
		}
		return m.catalog.Get(owner, id)
	}
	return m.resolve(owner)
}

func (m *DriveManager) driveLocked(d Drive) (vfs.VFS, error) {
	if entry, ok := m.drives[d.ID]; ok {
		if entry.owner != d.UserID {
			return nil, ErrNotFound
		}
		entry.lastUsed = time.Now()
		m.drives[d.ID] = entry
		return entry.drive, nil
	}
	drive, err := m.open(d)
	if err != nil {
		return nil, err
	}
	m.drives[d.ID] = driveEntry{mutations: new(sync.Mutex), owner: d.UserID, driver: string(d.Driver), drive: drive, lastUsed: time.Now()}
	return drive, nil
}

// Acquire는 사용 중인 드라이브가 유휴 정리나 로그아웃으로 닫히지 않도록 유지합니다.
// 반환된 release는 요청, 비동기 작업 또는 스트림이 끝날 때 호출해야 합니다.
func (m *DriveManager) Acquire(userID uuid.UUID) (vfs.VFS, func(), error) {
	return m.AcquireDrive(userID, uuid.Nil())
}

// AcquireDrive는 캐시 조회 전에도 소유권과 상태를 확인한다. 빈 UUID는 내부 기본값 선택에만 쓴다.
func (m *DriveManager) AcquireDrive(userID, id uuid.UUID) (vfs.VFS, func(), error) {
	selection, err := m.AcquireSelected(userID, id)
	return selection.VFS, selection.Release, err
}

func (m *DriveManager) ResolveDrive(owner, id uuid.UUID) (Drive, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resolveLocked(owner, id)
}

// DriveSelection은 획득한 저장소와 반납 함수, 실제 선택된 UUID를 함께 전달한다.
type DriveSelection struct {
	mutations *sync.Mutex
	owner     uuid.UUID
	transfers *driveTransferJournal
	quota     *driveQuota
	ID        uuid.UUID
	VFS       vfs.VFS
	Release   func()
}

func (m *DriveManager) AcquireSelected(owner, id uuid.UUID) (DriveSelection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, err := m.resolveLocked(owner, id)
	if err != nil {
		return DriveSelection{}, err
	}
	drive, release, err := m.acquireLocked(d)
	if err != nil {
		return DriveSelection{}, err
	}
	return DriveSelection{
		ID: d.ID, VFS: drive, Release: release, mutations: m.drives[d.ID].mutations,
		owner: d.UserID, transfers: m.transfers, quota: m.quotaLocked(d.UserID, d.ID),
	}, nil
}

func (m *DriveManager) quotaLocked(owner, id uuid.UUID) *driveQuota {
	if m.catalog == nil || m.catalog.cfg.MaxBytesPerDrive == 0 && m.catalog.cfg.MaxBytesPerUser == 0 {
		return nil
	}
	lock := m.quotaLocks[owner]
	if lock == nil {
		lock = new(sync.Mutex)
		m.quotaLocks[owner] = lock
	}
	return &driveQuota{
		manager: m, owner: owner, driveID: id, lock: lock,
		maxBytesPerDrive: m.catalog.cfg.MaxBytesPerDrive, maxBytesPerUser: m.catalog.cfg.MaxBytesPerUser,
	}
}

func (m *DriveManager) acquireLocked(d Drive) (vfs.VFS, func(), error) {
	drive, err := m.driveLocked(d)
	if err != nil {
		return nil, nil, err
	}
	if m.active == 0 {
		m.drained = make(chan struct{})
	}
	m.active++
	entry := m.drives[d.ID]
	entry.users++
	m.drives[d.ID] = entry
	var once sync.Once
	return drive, func() { once.Do(func() { m.release(d.ID) }) }, nil
}

func (m *DriveManager) release(driveID uuid.UUID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	defer func() {
		m.active--
		if m.active == 0 {
			close(m.drained)
		}
	}()
	entry, ok := m.drives[driveID]
	if !ok {
		return
	}
	entry.users--
	entry.lastUsed = time.Now()
	m.drives[driveID] = entry
	if entry.users == 0 && entry.closeRequested {
		delete(m.drives, driveID)
		if err := entry.drive.Close(); entry.closed != nil {
			entry.closed <- err
		} else if err != nil {
			log.Errorf("failed to close released drive: %v", err)
		}
	}
}

func (m *DriveManager) OpenCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.drives)
}

// OpenDriveDetails는 저장소를 새로 열지 않고 열린 드라이브의 상태를 반환합니다.
func (m *DriveManager) OpenDriveDetails() []types.OpenDriveRes {
	m.mu.Lock()
	drives := make([]types.OpenDriveRes, 0, len(m.drives))
	for id, entry := range m.drives {
		drives = append(drives, types.OpenDriveRes{
			DriveID: id, UserID: entry.owner, Driver: entry.driver, InUse: entry.users > 0,
		})
	}
	m.mu.Unlock()
	slices.SortFunc(drives, func(a, b types.OpenDriveRes) int {
		return strings.Compare(a.DriveID.String(), b.DriveID.String())
	})
	return drives
}

// BadgerResources는 열려 있는 Badger 드라이브의 리소스 현황을 반환합니다.
func (m *DriveManager) BadgerResources() ([]types.BadgerResourceRes, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	resources := make([]types.BadgerResourceRes, 0, len(m.drives))
	for id, entry := range m.drives {
		drive, ok := entry.drive.(*driverbadger.BadgerVFS)
		if !ok {
			continue
		}
		lsm, vlog, blockCache, indexCache, err := drive.Resources()
		if err != nil {
			return nil, err
		}
		resources = append(resources, types.BadgerResourceRes{
			DriveID: id, UserID: entry.owner, LSMSize: lsm, VlogSize: vlog,
			BlockCacheMaxCost: blockCache, IndexCacheMaxCost: indexCache,
		})
	}
	return resources, nil
}

func (m *DriveManager) Stats(userID uuid.UUID) (types.StorageStatRes, bool, error) {
	return m.DriveStats(userID, uuid.Nil())
}

func (m *DriveManager) DriveStats(userID, id uuid.UUID) (types.StorageStatRes, bool, error) {
	stats, wasOpen, err := m.driveStatsRaw(userID, id)
	if err != nil || m.catalog == nil {
		return stats, wasOpen, err
	}
	stats.DriveLimitBytes = m.catalog.cfg.MaxBytesPerDrive
	if stats.DriveLimitBytes > 0 {
		stats.DriveRemainingBytes = max(stats.DriveLimitBytes-stats.Size, 0)
	}
	stats.UserLimitBytes = m.catalog.cfg.MaxBytesPerUser
	if stats.UserLimitBytes > 0 {
		_, userUsed, err := m.userDriveUsage(userID, id)
		if err != nil {
			return types.StorageStatRes{}, wasOpen, err
		}
		stats.UserRemainingBytes = max(stats.UserLimitBytes-userUsed, 0)
	}
	return stats, wasOpen, nil
}

func (m *DriveManager) driveStatsRaw(userID, id uuid.UUID) (types.StorageStatRes, bool, error) {
	m.mu.Lock()
	d, err := m.resolveLocked(userID, id)
	if err != nil {
		m.mu.Unlock()
		return types.StorageStatRes{}, false, err
	}
	_, wasOpen := m.drives[d.ID]
	drive, release, err := m.acquireLocked(d)
	if err == nil && !wasOpen {
		// 통계 조회용 드라이브는 함께 사용하는 요청까지 끝나면 닫습니다.
		entry := m.drives[d.ID]
		entry.closeRequested = true
		m.drives[d.ID] = entry
	}
	m.mu.Unlock()
	if err != nil {
		return types.StorageStatRes{}, false, err
	}
	defer release()

	// 트리 조회와 집계 중에는 다른 사용자의 드라이브 접근을 막지 않습니다.
	tree, err := drive.Tree(vfs.Root)
	if err != nil {
		return types.StorageStatRes{}, wasOpen, err
	}
	var total types.StorageStatRes
	for node := range tree.Walk() {
		if node.Meta.Path == vfs.Root {
			continue
		}
		total.Items++
		total.Size += node.Meta.Size
	}
	return total, wasOpen, nil
}

// CloseDrive는 사용자 드라이브를 닫고, 사용 중이면 마지막 release까지 종료를 미룹니다.
func (m *DriveManager) CloseDrive(userID uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result error
	for id, entry := range m.drives {
		if entry.owner != userID {
			continue
		}
		if entry.users > 0 {
			entry.closeRequested = true
			m.drives[id] = entry
			continue
		}
		delete(m.drives, id)
		result = errors.Join(result, entry.drive.Close())
	}
	return result
}

func (m *DriveManager) gc() {
	defer m.wg.Done()
	interval := min(m.idleTimeout/2, time.Minute)
	if interval <= 0 {
		interval = m.idleTimeout
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case now := <-ticker.C:
			m.closeIdle(now)
		case <-m.stop:
			return
		}
	}
}

func (m *DriveManager) closeIdle(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, entry := range m.drives {
		if entry.users > 0 || now.Sub(entry.lastUsed) < m.idleTimeout {
			continue
		}
		if err := entry.drive.Close(); err != nil {
			log.Errorf("failed to close idle drive: %v", err)
		}
		delete(m.drives, id)
	}
}

// Close는 모든 드라이브 사용이 끝난 뒤 저장소를 닫습니다.
func (m *DriveManager) Close() error {
	return m.CloseWithContext(context.Background())
}

// CloseWithContext는 사용 종료를 기다리고, 제한 시간이 지나면 기존처럼 저장소를 닫습니다.
func (m *DriveManager) CloseWithContext(ctx context.Context) error {
	// 정리 작업 전에 신규 드라이브 개방을 차단합니다.
	m.mu.Lock()
	m.closed = true
	drained := m.drained
	m.mu.Unlock()
	m.stopOnce.Do(func() { close(m.stop) })
	m.wg.Wait()
	var err error
	select {
	case <-drained:
	default:
		select {
		case <-drained:
		case <-ctx.Done():
			// ponytail: 제한 시간 후 강제 종료를 유지하며, 안전한 중단에는 드라이버의 취소 지원이 필요합니다.
			err = ctx.Err()
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, entry := range m.drives {
		if entry.closed != nil {
			entry.closed <- os.ErrClosed
		}
		err = errors.Join(err, entry.drive.Close())
		delete(m.drives, id)
	}
	return err
}
