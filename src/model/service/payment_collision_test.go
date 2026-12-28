package service

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/GMWalletApp/epusdt/internal/testutil"
	"github.com/GMWalletApp/epusdt/model/dao"
	"github.com/GMWalletApp/epusdt/model/data"
	"github.com/GMWalletApp/epusdt/model/mdb"
	"github.com/GMWalletApp/epusdt/model/request"
	"github.com/GMWalletApp/epusdt/util/constant"
	"gorm.io/gorm"
)

func TestConcurrentOrdersGetDistinctPaymentTargets(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()
	if err := data.ReloadSettings(); err != nil {
		t.Fatal(err)
	}

	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatal(err)
	}

	const count = 40
	results := make(chan string, count)
	errs := make(chan error, count)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			resp, err := CreateTransaction(newCreateTransactionRequest(fmt.Sprintf("audit-%d", i), 1), nil)
			if err != nil {
				errs <- err
				return
			}
			results <- fmt.Sprintf("%s:%s:%.6f", resp.ReceiveAddress, resp.Token, resp.ActualAmount)
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	close(results)
	for err := range errs {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for target := range results {
		if seen[target] {
			t.Fatalf("duplicate payment target: %s", target)
		}
		seen[target] = true
	}
	if len(seen) != count {
		t.Fatalf("unique targets = %d, want %d", len(seen), count)
	}
	t.Logf("%d concurrent orders on one wallet received %d distinct amounts", count, len(seen))
}

func TestSwitchNetworkPreservesParentAndBoundsChildReservation(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()
	if err := data.ReloadSettings(); err != nil {
		t.Fatal(err)
	}

	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatal(err)
	}
	if _, err := data.AddWalletAddressWithNetwork(mdb.NetworkEthereum, "0x1111111111111111111111111111111111111111"); err != nil {
		t.Fatal(err)
	}
	parent, err := CreateTransaction(newCreateTransactionRequest("audit-parent", 1), nil)
	if err != nil {
		t.Fatal(err)
	}

	// Model an order created nine minutes ago with one minute left on its lock.
	now := time.Now().UTC().Truncate(time.Second)
	oldCreatedAt := now.Add(-9 * time.Minute)
	oldExpiry := now.Add(time.Minute)
	if err := dao.Mdb.Model(&mdb.Orders{}).Where("trade_id = ?", parent.TradeId).
		UpdateColumn("created_at", oldCreatedAt).Error; err != nil {
		t.Fatal(err)
	}
	if err := dao.RuntimeDB.Model(&mdb.TransactionLock{}).Where("trade_id = ?", parent.TradeId).
		UpdateColumn("expires_at", oldExpiry).Error; err != nil {
		t.Fatal(err)
	}
	childResp, err := SwitchNetwork(&request.SwitchNetworkRequest{
		TradeId: parent.TradeId,
		Token:   "USDT",
		Network: mdb.NetworkEthereum,
	})
	if err != nil {
		t.Fatal(err)
	}

	var parentLock mdb.TransactionLock
	if err := dao.RuntimeDB.Where("trade_id = ?", parent.TradeId).Take(&parentLock).Error; err != nil {
		t.Fatal(err)
	}
	if !parentLock.ExpiresAt.Equal(oldExpiry) {
		t.Fatalf("parent reservation changed: got %v, want %v", parentLock.ExpiresAt, oldExpiry)
	}
	parentAfter, err := data.GetOrderInfoByTradeId(parent.TradeId)
	if err != nil {
		t.Fatal(err)
	}
	if !parentAfter.CreatedAt.StdTime().Equal(oldCreatedAt) {
		t.Fatalf("parent created_at changed: got %v, want %v", parentAfter.CreatedAt.StdTime(), oldCreatedAt)
	}
	childOrder, err := data.GetOrderInfoByTradeId(childResp.TradeId)
	if err != nil {
		t.Fatal(err)
	}
	if !childOrder.CreatedAt.StdTime().Equal(oldCreatedAt) {
		t.Fatalf("child created_at = %v, want parent's original %v", childOrder.CreatedAt.StdTime(), oldCreatedAt)
	}
	var childLock mdb.TransactionLock
	if err := dao.RuntimeDB.Where("trade_id = ?", childResp.TradeId).Take(&childLock).Error; err != nil {
		t.Fatal(err)
	}
	if childLock.ExpiresAt.After(oldExpiry.Add(time.Second)) {
		t.Fatalf("child reservation %v exceeded parent's original deadline %v", childLock.ExpiresAt, oldExpiry)
	}

	// Before the original deadline, the parent's reservation still prevents collisions.
	next, err := CreateTransaction(newCreateTransactionRequest("audit-next", 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	if next.ReceiveAddress != parent.ReceiveAddress || next.ActualAmount == parent.ActualAmount {
		t.Fatal("the next order must receive a different amount on the same wallet while parent lock is active")
	}
	if parentAfter.Status != mdb.StatusWaitPay || next.Status != mdb.StatusWaitPay {
		t.Fatal("both independent parent orders must still be waiting")
	}

	// At the original deadline, both parent and child reservations are eligible for cleanup.
	cleanupCutoff := oldExpiry.Add(time.Second).UTC().Format("2006-01-02 15:04:05")
	if err := dao.RuntimeDB.Where(data.SQLiteTimestampUTCExpr("expires_at")+" <= ?", cleanupCutoff).
		Delete(&mdb.TransactionLock{}).Error; err != nil {
		t.Fatal(err)
	}
	var remaining int64
	if err := dao.RuntimeDB.Model(&mdb.TransactionLock{}).
		Where("trade_id IN ?", []string{parent.TradeId, childResp.TradeId}).
		Count(&remaining).Error; err != nil || remaining != 0 {
		t.Fatalf("parent/child locks still held past original deadline: remaining=%d err=%v", remaining, err)
	}
}

func TestSwitchNetworkReusingChildPreservesReservationsAndSelection(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()
	if err := data.ReloadSettings(); err != nil {
		t.Fatal(err)
	}
	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatal(err)
	}
	if _, err := data.AddWalletAddressWithNetwork(mdb.NetworkEthereum, "0x1111111111111111111111111111111111111111"); err != nil {
		t.Fatal(err)
	}
	parent, err := CreateTransaction(newCreateTransactionRequest("reuse-parent", 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	req := &request.SwitchNetworkRequest{TradeId: parent.TradeId, Token: "USDT", Network: mdb.NetworkEthereum}
	child, err := SwitchNetwork(req)
	if err != nil {
		t.Fatal(err)
	}
	oldCreatedAt := time.Now().UTC().Truncate(time.Second).Add(-9 * time.Minute)
	oldExpiry := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	for _, id := range []string{parent.TradeId, child.TradeId} {
		if err := dao.Mdb.Model(&mdb.Orders{}).Where("trade_id = ?", id).
			UpdateColumn("created_at", oldCreatedAt).Error; err != nil {
			t.Fatal(err)
		}
		if err := dao.RuntimeDB.Model(&mdb.TransactionLock{}).Where("trade_id = ?", id).
			UpdateColumn("expires_at", oldExpiry).Error; err != nil {
			t.Fatal(err)
		}
	}
	reused, err := SwitchNetwork(req)
	if err != nil || reused.TradeId != child.TradeId {
		t.Fatalf("reuse: %+v, %v", reused, err)
	}
	for _, id := range []string{parent.TradeId, child.TradeId} {
		var lock mdb.TransactionLock
		if err := dao.RuntimeDB.Where("trade_id = ?", id).Take(&lock).Error; err != nil {
			t.Fatal(err)
		}
		row, err := data.GetOrderInfoByTradeId(id)
		if err != nil || row.IsSelected != (id == child.TradeId) {
			t.Fatalf("inconsistent selection for %s: row=%+v err=%v", id, row, err)
		}
		if !row.CreatedAt.StdTime().Equal(oldCreatedAt) {
			t.Fatalf("reusing child mutated created_at for %s: got %v, want %v", id, row.CreatedAt.StdTime(), oldCreatedAt)
		}
		if !lock.ExpiresAt.Equal(oldExpiry) {
			t.Fatalf("reusing child mutated lock expiry for %s: got %v, want %v", id, lock.ExpiresAt, oldExpiry)
		}
	}
	// A historical database may have both records marked selected.
	if err := dao.Mdb.Model(&mdb.Orders{}).Where("trade_id = ?", parent.TradeId).Update("is_selected", true).Error; err != nil {
		t.Fatal(err)
	}
	resumed, err := GetCheckoutCounterByTradeId(parent.TradeId)
	if err != nil || resumed.TradeId != child.TradeId || resumed.ExpirationTime != reused.ExpirationTime {
		t.Fatalf("resume child: %+v, %v", resumed, err)
	}
	req.Network = mdb.NetworkTron
	if _, err := SwitchNetwork(req); err != nil {
		t.Fatal(err)
	}
	resumed, err = GetCheckoutCounterByTradeId(parent.TradeId)
	if err != nil || resumed.TradeId != parent.TradeId || !resumed.IsSelected {
		t.Fatalf("resume parent: %+v, %v", resumed, err)
	}
	unselected, err := data.GetOrderInfoByTradeId(child.TradeId)
	if err != nil || unselected.IsSelected {
		t.Fatal("stale child selection", err)
	}
	for _, id := range []string{parent.TradeId, child.TradeId} {
		var lock mdb.TransactionLock
		if err := dao.RuntimeDB.Where("trade_id = ?", id).Take(&lock).Error; err != nil {
			t.Fatal(err)
		}
		row, err := data.GetOrderInfoByTradeId(id)
		if err != nil || !row.CreatedAt.StdTime().Equal(oldCreatedAt) || !lock.ExpiresAt.Equal(oldExpiry) {
			t.Fatalf("switching back to parent mutated timestamps/locks for %s: created_at=%v lock=%v err=%v", id, row.CreatedAt.StdTime(), lock.ExpiresAt, err)
		}
	}
}

func TestSwitchNetworkFailedSelectionRollsBackNewChild(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()
	if err := data.ReloadSettings(); err != nil {
		t.Fatal(err)
	}
	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatal(err)
	}
	if _, err := data.AddWalletAddressWithNetwork(mdb.NetworkEthereum, "0x1111111111111111111111111111111111111111"); err != nil {
		t.Fatal(err)
	}
	parent, err := CreateTransaction(newCreateTransactionRequest("conflict-parent", 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	previousWatch := AcquirePaymentWatch
	t.Cleanup(func() { AcquirePaymentWatch = previousWatch })
	// Simulate the parent expiring concurrently right before persisting and selecting the child.
	AcquirePaymentWatch = func(string, string) (func(), error) {
		if err := dao.Mdb.Model(&mdb.Orders{}).Where("trade_id = ?", parent.TradeId).
			UpdateColumn("status", mdb.StatusExpired).Error; err != nil {
			return nil, err
		}
		return func() {}, nil
	}
	req := &request.SwitchNetworkRequest{TradeId: parent.TradeId, Token: "USDT", Network: mdb.NetworkEthereum}
	if _, err := SwitchNetwork(req); !errors.Is(err, constant.OrderStatusConflict) {
		t.Fatalf("switch error = %v, want status conflict", err)
	}
	count, err := data.CountSubOrders(parent.TradeId)
	if err != nil || count != 0 {
		t.Fatalf("failed switch left %d child orders: %v", count, err)
	}
	var childLocks int64
	if err := dao.RuntimeDB.Model(&mdb.TransactionLock{}).Where("trade_id <> ?", parent.TradeId).Count(&childLocks).Error; err != nil || childLocks != 0 {
		t.Fatalf("failed switch leaked %d child reservations: %v", childLocks, err)
	}
}

func TestLateSettlementDoesNotReleaseReassignedTarget(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()
	if err := data.ReloadSettings(); err != nil {
		t.Fatal(err)
	}
	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatal(err)
	}
	old, err := CreateTransaction(newCreateTransactionRequest("late-payment-old", 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := dao.Mdb.Model(&mdb.Orders{}).Where("trade_id = ?", old.TradeId).
		UpdateColumn("status", mdb.StatusExpired).Error; err != nil {
		t.Fatal(err)
	}
	if err := dao.RuntimeDB.Model(&mdb.TransactionLock{}).Where("trade_id = ?", old.TradeId).
		UpdateColumn("expires_at", time.Now().Add(-time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	current, err := CreateTransaction(newCreateTransactionRequest("late-payment-new", 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	if current.ActualAmount != old.ActualAmount {
		t.Fatal("expired target was not reused")
	}
	if err := orderProcessingWithAllowedStatuses(&request.OrderProcessingRequest{
		TradeId: old.TradeId, BlockTransactionId: "previous-payment",
	}, adminManualPaymentStatuses); err != nil {
		t.Fatal(err)
	}
	owner, err := data.GetTradeIdByWalletAddressAndAmountAndToken(
		mdb.NetworkTron, current.ReceiveAddress, current.Token, current.ActualAmount)
	if err != nil || owner != current.TradeId {
		t.Fatalf("settling the old order changed the new owner: owner=%q err=%v", owner, err)
	}
}

func TestParentSettlementRetainsLockWhenChildExpirationFails(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()
	if err := data.ReloadSettings(); err != nil {
		t.Fatal(err)
	}
	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatal(err)
	}
	parent, err := CreateTransaction(newCreateTransactionRequest("expire-failure-parent", 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	child := &mdb.Orders{
		TradeId: "expire-failure-child", OrderId: "expire-failure-child", ParentTradeId: parent.TradeId,
		Network: mdb.NetworkTron, Token: "USDT", ReceiveAddress: parent.ReceiveAddress,
		ActualAmount: 2, Status: mdb.StatusWaitPay,
	}
	if err := dao.Mdb.Create(child).Error; err != nil {
		t.Fatal(err)
	}
	if err := data.LockTransaction(child.Network, child.ReceiveAddress, child.Token, child.TradeId, child.ActualAmount, time.Hour); err != nil {
		t.Fatal(err)
	}
	const callback = "test:fail-child-expiration"
	if err := dao.Mdb.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		if updates, ok := tx.Statement.Dest.(map[string]interface{}); ok && updates["status"] == mdb.StatusExpired {
			tx.AddError(errors.New("injected child expiration failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer dao.Mdb.Callback().Update().Remove(callback)
	if err := OrderProcessing(&request.OrderProcessingRequest{
		TradeId: parent.TradeId, BlockTransactionId: "expire-failure-payment",
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := data.GetOrderInfoByTradeId(child.TradeId)
	if err != nil || pending.Status != mdb.StatusWaitPay {
		t.Fatalf("child did not remain pending after the injected failure: order=%+v err=%v", pending, err)
	}
	owner, err := data.GetTradeIdByWalletAddressAndAmountAndToken(child.Network, child.ReceiveAddress, child.Token, child.ActualAmount)
	if err != nil || owner != child.TradeId {
		t.Fatalf("failed child expiration released its reservation: owner=%q err=%v", owner, err)
	}
}
