package service

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/GMWalletApp/epusdt/internal/testutil"
	"github.com/GMWalletApp/epusdt/model/dao"
	"github.com/GMWalletApp/epusdt/model/mdb"
	"github.com/GMWalletApp/epusdt/util/constant"
	"github.com/GMWalletApp/epusdt/util/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestSubmitManualPaymentLogsVerificationCauseWithoutRpcSecrets(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	core, observed := observer.New(zapcore.WarnLevel)
	previousLogger := log.Sugar
	log.Sugar = zap.New(core).Sugar()
	defer func() { log.Sugar = previousLogger }()

	order := &mdb.Orders{TradeId: "trade_log_cause", OrderId: "order_log_cause", Status: mdb.StatusWaitPay, Network: mdb.NetworkTron, Token: "USDT"}
	if err := dao.Mdb.Create(order).Error; err != nil {
		t.Fatalf("create order: %v", err)
	}
	restore := SetManualOrderPaymentValidatorForTest(func(*mdb.Orders, string) (string, error) {
		return "", fmt.Errorf("fetch transaction receipt: %w", &url.Error{
			Op:  "Post",
			URL: "https://user:pass-secret@rpc.example.com/v3/path-secret?token=query-secret",
			Err: errors.New("connection refused"),
		})
	})
	defer restore()

	if _, err := SubmitManualPayment(order.TradeId, "abc123"); err != constant.ManualPaymentVerifyErr {
		t.Fatalf("SubmitManualPayment error = %v, want %v", err, constant.ManualPaymentVerifyErr)
	}

	entries := observed.All()
	if len(entries) != 1 {
		t.Fatalf("warning logs = %d, want 1; all=%v", len(entries), entries)
	}
	message := entries[0].Message
	for _, want := range []string{"trade_id=trade_log_cause", "network=tron", "fetch transaction receipt", `"https://rpc.example.com"`, "connection refused"} {
		if !strings.Contains(message, want) {
			t.Errorf("log %q does not contain %q", message, want)
		}
	}
	if strings.Contains(message, "secret") {
		t.Errorf("log leaked RPC credentials: %q", message)
	}
}
