package repo

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
)

const testCodeValidity = 5 * time.Minute

func newTestCode(t *testing.T, code string, now time.Time) *models.RegisterCode {
	t.Helper()
	return models.NewRegisterCode(code, "alice", "给测试机用", now, testCodeValidity)
}

func TestRegisterCodeRepo_CreateAndFind(t *testing.T) {
	db := openRepoTestDB(t, &models.RegisterCode{})
	ctx := context.Background()
	r := NewRegisterCodeRepo(db)

	now := time.UnixMilli(1_700_000_000_000)
	if err := r.Create(ctx, newTestCode(t, "rc_abc", now)); err != nil {
		t.Fatalf("创建注册码失败: %v", err)
	}

	got, err := r.FindByCode(ctx, "rc_abc")
	if err != nil {
		t.Fatalf("查询注册码失败: %v", err)
	}
	if got == nil || got.Username != "alice" {
		t.Fatalf("未查到注册码: %+v", got)
	}
	if got.ExpiresAt != now.Add(testCodeValidity).UnixMilli() {
		t.Fatalf("过期时间不符: %d", got.ExpiresAt)
	}
	if got.Status(now.UnixMilli()) != models.RegisterCodeStatusUnused {
		t.Fatalf("新建的码应是 unused, got=%s", got.Status(now.UnixMilli()))
	}

	missing, err := r.FindByCode(ctx, "rc_nope")
	if err != nil || missing != nil {
		t.Fatalf("未命中应返回 (nil,nil), got=(%+v,%v)", missing, err)
	}
}

// 注册码只能被消费一次——这是「一次性」的全部含义。
func TestRegisterCodeRepo_ConsumeTwiceFails(t *testing.T) {
	db := openRepoTestDB(t, &models.RegisterCode{})
	ctx := context.Background()
	r := NewRegisterCodeRepo(db)

	now := time.UnixMilli(1_700_000_000_000)
	if err := r.Create(ctx, newTestCode(t, "rc_once", now)); err != nil {
		t.Fatalf("创建注册码失败: %v", err)
	}

	usedAt := now.Add(time.Minute).UnixMilli()
	ok, err := r.Consume(ctx, "rc_once", "dev_1", usedAt)
	if err != nil || !ok {
		t.Fatalf("首次消费应成功, ok=%v err=%v", ok, err)
	}

	ok, err = r.Consume(ctx, "rc_once", "dev_2", usedAt+1000)
	if err != nil {
		t.Fatalf("二次消费不该报错, 应返回 false: %v", err)
	}
	if ok {
		t.Fatal("同一个注册码被消费了两次")
	}

	got, _ := r.FindByCode(ctx, "rc_once")
	if got.UsedAt != usedAt || got.UsedBy != "dev_1" {
		t.Fatalf("使用记录不符: %+v", got)
	}
	if got.Status(usedAt+1000) != models.RegisterCodeStatusUsed {
		t.Fatalf("状态应为 used, got=%s", got.Status(usedAt+1000))
	}
}

func TestRegisterCodeRepo_ConsumeExpiredAndUnknownFails(t *testing.T) {
	db := openRepoTestDB(t, &models.RegisterCode{})
	ctx := context.Background()
	r := NewRegisterCodeRepo(db)

	now := time.UnixMilli(1_700_000_000_000)
	if err := r.Create(ctx, newTestCode(t, "rc_exp", now)); err != nil {
		t.Fatalf("创建注册码失败: %v", err)
	}

	expiredAt := now.Add(testCodeValidity).UnixMilli()
	ok, err := r.Consume(ctx, "rc_exp", "dev_1", expiredAt)
	if err != nil {
		t.Fatalf("消费过期码不该报错: %v", err)
	}
	if ok {
		t.Fatal("过期注册码不该被消费成功")
	}

	// 恰好到点也算过期（expires_at > now 才放行）。
	ok, _ = r.Consume(ctx, "rc_exp", "dev_1", expiredAt-1)
	if !ok {
		t.Fatal("过期前 1ms 仍应可用")
	}

	if ok, _ := r.Consume(ctx, "rc_unknown", "dev_9", now.UnixMilli()); ok {
		t.Fatal("不存在的注册码不该消费成功")
	}
}

// 并发抢同一个码：只有一个请求能拿到设备身份，其余必须失败。
// 这防的是「先查后改」被并发打穿成双花。
func TestRegisterCodeRepo_ConsumeConcurrentOnlyOneWins(t *testing.T) {
	db := openRepoTestDB(t, &models.RegisterCode{})
	ctx := context.Background()
	r := NewRegisterCodeRepo(db)

	now := time.UnixMilli(1_700_000_000_000)
	if err := r.Create(ctx, newTestCode(t, "rc_race", now)); err != nil {
		t.Fatalf("创建注册码失败: %v", err)
	}

	const workers = 8
	var wins atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			ok, err := r.Consume(ctx, "rc_race", "dev_"+string(rune('a'+idx)), now.Add(time.Minute).UnixMilli())
			if err != nil {
				errs[idx] = err
				return
			}
			if ok {
				wins.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d 消费出错: %v", i, err)
		}
	}
	if got := wins.Load(); got != 1 {
		t.Fatalf("并发消费成功次数应为 1, got=%d", got)
	}
}

func TestRegisterCodeRepo_StatusDerivation(t *testing.T) {
	now := int64(1_700_000_000_000)
	cases := []struct {
		name string
		rc   models.RegisterCode
		want models.RegisterCodeStatus
	}{
		{"未使用未过期", models.RegisterCode{ExpiresAt: now + 1000}, models.RegisterCodeStatusUnused},
		{"已使用优先于过期", models.RegisterCode{ExpiresAt: now - 1000, UsedAt: now - 500}, models.RegisterCodeStatusUsed},
		{"已过期", models.RegisterCode{ExpiresAt: now}, models.RegisterCodeStatusExpired},
		{"无过期时间视为未使用", models.RegisterCode{}, models.RegisterCodeStatusUnused},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.rc.Status(now); got != c.want {
				t.Fatalf("got=%s want=%s", got, c.want)
			}
		})
	}
}

func TestRegisterCodeRepo_ListRecent(t *testing.T) {
	db := openRepoTestDB(t, &models.RegisterCode{})
	ctx := context.Background()
	r := NewRegisterCodeRepo(db)

	base := time.UnixMilli(1_700_000_000_000)
	for i, code := range []string{"rc_old", "rc_mid", "rc_new"} {
		rc := newTestCode(t, code, base.Add(time.Duration(i)*time.Minute))
		if err := r.Create(ctx, rc); err != nil {
			t.Fatalf("创建注册码失败: %v", err)
		}
	}

	list, err := r.ListRecent(ctx, 2)
	if err != nil {
		t.Fatalf("列出注册码失败: %v", err)
	}
	if len(list) != 2 || list[0].Code != "rc_new" {
		t.Fatalf("应按创建时间倒序取 2 条, got=%+v", list)
	}

	all, err := r.ListRecent(ctx, 0)
	if err != nil {
		t.Fatalf("列出注册码失败: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("limit<=0 应使用默认值, got=%d", len(all))
	}

	empty, err := NewRegisterCodeRepo(openRepoTestDB(t, &models.RegisterCode{})).ListRecent(ctx, 10)
	if err != nil {
		t.Fatalf("空表查询失败: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("空表应返回空切片而不是 nil, got=%v", empty)
	}
}

func TestRegisterCodeRepo_DeleteStale(t *testing.T) {
	db := openRepoTestDB(t, &models.RegisterCode{})
	ctx := context.Background()
	r := NewRegisterCodeRepo(db)

	base := time.UnixMilli(1_700_000_000_000)
	retain := int64(24 * time.Hour / time.Millisecond)
	now := base.Add(48 * time.Hour)

	// 1) 很久以前用过 → 删
	usedLongAgo := newTestCode(t, "rc_used_old", base)
	usedLongAgo.UsedAt = base.UnixMilli() + 1
	usedLongAgo.UsedBy = "dev_1"
	// 2) 刚用过 → 留
	usedRecently := newTestCode(t, "rc_used_new", base)
	usedRecently.UsedAt = now.UnixMilli() - 1000
	usedRecently.UsedBy = "dev_2"
	// 3) 很久以前就过期且没用 → 删
	expiredLongAgo := newTestCode(t, "rc_exp_old", base)
	// 4) 还有效 → 留
	stillValid := models.NewRegisterCode("rc_valid", "alice", "", now, testCodeValidity)

	for _, rc := range []*models.RegisterCode{usedLongAgo, usedRecently, expiredLongAgo, stillValid} {
		if err := r.Create(ctx, rc); err != nil {
			t.Fatalf("创建注册码失败: %v", err)
		}
	}

	deleted, err := r.DeleteStale(ctx, now.UnixMilli(), retain)
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("应删除 2 条, got=%d", deleted)
	}

	remaining, _ := r.ListRecent(ctx, 10)
	names := map[string]bool{}
	for _, rc := range remaining {
		names[rc.Code] = true
	}
	if !names["rc_used_new"] || !names["rc_valid"] {
		t.Fatalf("误删了仍需要的注册码: %+v", names)
	}
	if names["rc_used_old"] || names["rc_exp_old"] {
		t.Fatalf("陈旧的注册码未被清理: %+v", names)
	}
}

// TestListUsable_OnlyReturnsUsable 管理端默认只看「现在还能用」的码。
//
// 已使用 / 已过期的码不进这个集合：它们没法再注册、也没法撤回，
// 列在页面上只会让人误以为「这里有一堆还能用的」。
func TestListUsable_OnlyReturnsUsable(t *testing.T) {
	db := openRepoTestDB(t, &models.RegisterCode{})
	ctx := context.Background()
	r := NewRegisterCodeRepo(db)

	now := time.UnixMilli(1_700_000_000_000)

	// 可用：刚生成，未使用
	if err := r.Create(ctx, newTestCode(t, "rc_usable", now)); err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	// 已使用：有效期内但 used_at 非 0
	used := newTestCode(t, "rc_used", now)
	used.UsedAt = now.UnixMilli()
	if err := r.Create(ctx, used); err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	// 已过期：5 分钟有效期，一小时前生成
	if err := r.Create(ctx, newTestCode(t, "rc_expired", now.Add(-time.Hour))); err != nil {
		t.Fatalf("创建失败: %v", err)
	}

	list, err := r.ListUsable(ctx, now.UnixMilli())
	if err != nil {
		t.Fatalf("查询可用码失败: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("应只剩 1 张可用码，实际 %d 张: %+v", len(list), list)
	}
	if list[0].Code != "rc_usable" {
		t.Fatalf("可用码不对: %s", list[0].Code)
	}

	// 空集合必须是非 nil 切片，前端才不会拿到 null
	if _, err := r.ListUsable(ctx, now.Add(2*time.Hour).UnixMilli()); err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	empty, _ := r.ListUsable(ctx, now.Add(2*time.Hour).UnixMilli())
	if empty == nil {
		t.Fatalf("无可用码时应返回空切片而不是 nil")
	}
	if len(empty) != 0 {
		t.Fatalf("过期后不应有可用码，实际 %d 张", len(empty))
	}
}
