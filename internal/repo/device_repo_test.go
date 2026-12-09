package repo

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// testDBSeq 让同一个测试内多次建库也能各自独立
// （dsn 相同 = 命中同一个共享内存库，不递增的话第二次拿到的还是老数据）。
var testDBSeq atomic.Int64

// openRepoTestDB 建一个进程内 SQLite（内存模式）并迁移给定模型。
// dsn 里带上测试名 + 序号，保证各测试之间互不干扰。
func openRepoTestDB(t *testing.T, entities ...any) *gorm.DB {
	t.Helper()
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	name = fmt.Sprintf("%s_%d", name, testDBSeq.Add(1))
	dsn := "file:" + name + "?mode=memory&cache=shared&_pragma=busy_timeout(10000)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("打开内存数据库失败: %v", err)
	}
	if err := db.AutoMigrate(entities...); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	return db
}

func newTestDevice(id, fingerprint, username string, status models.DeviceStatus) *models.Device {
	return &models.Device{
		ID:          id,
		Fingerprint: fingerprint,
		Model:       "Pixel 7",
		OSVersion:   "14",
		AppVersion:  "1.0.0",
		APIKeyID:    "key_" + id,
		PublicKey:   "-----BEGIN PUBLIC KEY-----\nMOCK\n-----END PUBLIC KEY-----\n",
		Username:    username,
		Status:      status,
		CreatedAt:   1_700_000_000_000,
	}
}

func TestDeviceRepo_CreateAndFind(t *testing.T) {
	db := openRepoTestDB(t, &models.Device{})
	ctx := context.Background()
	r := NewDeviceRepo(db)

	if err := r.Create(ctx, newTestDevice("dev_1", "fp_1", "alice", models.DeviceStatusActive)); err != nil {
		t.Fatalf("创建设备失败: %v", err)
	}

	got, err := r.FindByFingerprint(ctx, "fp_1")
	if err != nil {
		t.Fatalf("按指纹查询失败: %v", err)
	}
	if got == nil || got.ID != "dev_1" {
		t.Fatalf("按指纹未查到设备, got=%+v", got)
	}
	if got.Username != "alice" || got.Status != models.DeviceStatusActive {
		t.Fatalf("字段不符: %+v", got)
	}
	if got.PublicKey == "" {
		t.Fatal("公钥未保存")
	}

	byID, err := r.FindByID(ctx, "dev_1")
	if err != nil || byID == nil || byID.Fingerprint != "fp_1" {
		t.Fatalf("按 ID 查询失败: dev=%+v err=%v", byID, err)
	}
}

func TestDeviceRepo_FindMissingReturnsNil(t *testing.T) {
	db := openRepoTestDB(t, &models.Device{})
	ctx := context.Background()
	r := NewDeviceRepo(db)

	if d, err := r.FindByFingerprint(ctx, "nope"); err != nil || d != nil {
		t.Fatalf("未命中应返回 (nil,nil), got=(%+v,%v)", d, err)
	}
	if d, err := r.FindByID(ctx, "dev_nope"); err != nil || d != nil {
		t.Fatalf("未命中应返回 (nil,nil), got=(%+v,%v)", d, err)
	}
}

// 同一台手机只能有一行设备记录，否则「一机一密」会被绕过。
func TestDeviceRepo_DuplicateFingerprintRejected(t *testing.T) {
	db := openRepoTestDB(t, &models.Device{})
	ctx := context.Background()
	r := NewDeviceRepo(db)

	if err := r.Create(ctx, newTestDevice("dev_1", "fp_dup", "alice", models.DeviceStatusActive)); err != nil {
		t.Fatalf("首次创建失败: %v", err)
	}
	err := r.Create(ctx, newTestDevice("dev_2", "fp_dup", "bob", models.DeviceStatusActive))
	if err == nil {
		t.Fatal("重复指纹应当被唯一索引拒绝")
	}
}

func TestDeviceRepo_UpdateStatus(t *testing.T) {
	db := openRepoTestDB(t, &models.Device{})
	ctx := context.Background()
	r := NewDeviceRepo(db)

	if err := r.Create(ctx, newTestDevice("dev_1", "fp_1", "alice", models.DeviceStatusActive)); err != nil {
		t.Fatalf("创建设备失败: %v", err)
	}
	if err := r.UpdateStatus(ctx, "dev_1", models.DeviceStatusRevoked); err != nil {
		t.Fatalf("更新状态失败: %v", err)
	}
	got, _ := r.FindByID(ctx, "dev_1")
	if got.Status != models.DeviceStatusRevoked {
		t.Fatalf("状态未更新, got=%s", got.Status)
	}

	if err := r.UpdateStatus(ctx, "dev_nope", models.DeviceStatusRevoked); err == nil {
		t.Fatal("更新不存在的设备应当报错")
	}
}

// 吊销后重新注册：复用同一行，公钥和 Key 都要被新值覆盖。
func TestDeviceRepo_SaveOverwritesRevokedDevice(t *testing.T) {
	db := openRepoTestDB(t, &models.Device{})
	ctx := context.Background()
	r := NewDeviceRepo(db)

	d := newTestDevice("dev_1", "fp_1", "alice", models.DeviceStatusRevoked)
	if err := r.Create(ctx, d); err != nil {
		t.Fatalf("创建设备失败: %v", err)
	}

	d.PublicKey = "NEW-KEY"
	d.APIKeyID = "key_new"
	d.Status = models.DeviceStatusActive
	if err := r.Save(ctx, d); err != nil {
		t.Fatalf("保存失败: %v", err)
	}

	got, _ := r.FindByID(ctx, "dev_1")
	if got.PublicKey != "NEW-KEY" || got.APIKeyID != "key_new" || got.Status != models.DeviceStatusActive {
		t.Fatalf("重新注册未覆盖字段: %+v", got)
	}
	if got.CreatedAt != d.CreatedAt {
		t.Fatalf("创建时间不该被改写: %d", got.CreatedAt)
	}
}

func TestDeviceRepo_TouchLastSeen(t *testing.T) {
	db := openRepoTestDB(t, &models.Device{})
	ctx := context.Background()
	r := NewDeviceRepo(db)

	if err := r.Create(ctx, newTestDevice("dev_1", "fp_1", "alice", models.DeviceStatusActive)); err != nil {
		t.Fatalf("创建设备失败: %v", err)
	}
	if err := r.TouchLastSeen(ctx, "dev_1", "10.0.0.9", 1_700_000_500_000); err != nil {
		t.Fatalf("更新最近活跃失败: %v", err)
	}
	got, _ := r.FindByID(ctx, "dev_1")
	if got.LastSeenAt != 1_700_000_500_000 || got.LastIP != "10.0.0.9" {
		t.Fatalf("最近活跃未更新: %+v", got)
	}
}

func TestDeviceRepo_List(t *testing.T) {
	db := openRepoTestDB(t, &models.Device{})
	ctx := context.Background()
	r := NewDeviceRepo(db)

	old := newTestDevice("dev_old", "fp_old", "alice", models.DeviceStatusActive)
	old.CreatedAt = 1_000
	fresh := newTestDevice("dev_new", "fp_new", "alice", models.DeviceStatusActive)
	fresh.CreatedAt = 2_000
	for _, d := range []*models.Device{old, fresh} {
		if err := r.Create(ctx, d); err != nil {
			t.Fatalf("创建设备失败: %v", err)
		}
	}

	list, err := r.List(ctx)
	if err != nil {
		t.Fatalf("列出设备失败: %v", err)
	}
	if len(list) != 2 || list[0].ID != "dev_new" {
		t.Fatalf("应按创建时间倒序, got=%+v", list)
	}

	empty, err := NewDeviceRepo(openRepoTestDB(t, &models.Device{})).List(ctx)
	if err != nil {
		t.Fatalf("空列表查询失败: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("空表应返回空切片而不是 nil, got=%v", empty)
	}
}

func TestDeviceRepo_PublicKeyHiddenFromJSON(t *testing.T) {
	d := newTestDevice("dev_1", "fp_1", "alice", models.DeviceStatusActive)
	// PublicKey 标了 json:"-"，确认没有意外泄漏到接口响应里。
	if strings.Contains(mustJSON(t, d), "BEGIN PUBLIC KEY") {
		t.Fatal("公钥不应出现在 JSON 序列化结果里")
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("JSON 序列化失败: %v", err)
	}
	return string(b)
}
