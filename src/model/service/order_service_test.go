package service

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	scanner "github.com/GMWalletApp/ChainScanner"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GMWalletApp/epusdt/config"
	"github.com/GMWalletApp/epusdt/internal/testutil"
	"github.com/GMWalletApp/epusdt/model/dao"
	"github.com/GMWalletApp/epusdt/model/data"
	"github.com/GMWalletApp/epusdt/model/mdb"
	"github.com/GMWalletApp/epusdt/model/request"
	"github.com/GMWalletApp/epusdt/util/constant"
	"github.com/GMWalletApp/epusdt/util/http_client"
	"github.com/go-resty/resty/v2"
	"github.com/spf13/viper"
	"github.com/xssnick/tonutils-go/address"
	"gorm.io/gorm"
)

func newCreateTransactionRequest(orderID string, amount float64) *request.CreateTransactionRequest {
	return &request.CreateTransactionRequest{
		OrderId:   orderID,
		Currency:  "CNY",
		Token:     "USDT",
		Network:   "tron",
		Amount:    amount,
		NotifyUrl: "https://93.184.216.34/callback",
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestGenerateCodeFormat(t *testing.T) {
	tradeID := GenerateCode()

	if len(tradeID) != 24 {
		t.Fatalf("trade id length = %d, want 24", len(tradeID))
	}
	if strings.Contains(tradeID, "=") {
		t.Fatalf("trade id = %q, contains padding '='", tradeID)
	}
	for _, ch := range tradeID {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' {
			continue
		}
		t.Fatalf("trade id = %q, contains non URL-safe character %q", tradeID, ch)
	}

	decoded, err := base64.RawURLEncoding.DecodeString(tradeID)
	if err != nil {
		t.Fatalf("decode trade id %q: %v", tradeID, err)
	}
	if len(decoded) != 18 {
		t.Fatalf("decoded trade id length = %d, want 18", len(decoded))
	}
}

func installMockHTTPClient(t *testing.T, handler roundTripFunc) {
	t.Helper()

	oldFactory := http_client.ClientFactory
	http_client.ClientFactory = func() *resty.Client {
		client := resty.NewWithClient(&http.Client{Transport: handler})
		client.SetTimeout(10 * time.Second)
		return client
	}
	t.Cleanup(func() {
		http_client.ClientFactory = oldFactory
	})
}

func TestCreateTransactionRejectsPrivateNotifyURL(t *testing.T) {
	req := newCreateTransactionRequest("order_private_notify_url", 1)
	req.NotifyUrl = "http://127.0.0.1/notify"

	if _, err := CreateTransaction(req, nil); err != constant.NotifyURLErr {
		t.Fatalf("CreateTransaction error = %v, want %v", err, constant.NotifyURLErr)
	}
}

func TestCreateTransactionCreatesWaitSelectPlaceholderWithoutTokenNetwork(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	req := newCreateTransactionRequest("order_wait_select_1", 12.34)
	req.Token = ""
	req.Network = ""
	resp, err := CreateTransaction(req, nil)
	if err != nil {
		t.Fatalf("create placeholder transaction: %v", err)
	}
	if resp.Status != mdb.StatusWaitSelect {
		t.Fatalf("response status = %d, want %d", resp.Status, mdb.StatusWaitSelect)
	}
	if resp.Token != "" || resp.ReceiveAddress != "" || resp.ActualAmount != 0 {
		t.Fatalf("placeholder chain fields = token %q address %q actual %.4f", resp.Token, resp.ReceiveAddress, resp.ActualAmount)
	}

	order, err := data.GetOrderInfoByTradeId(resp.TradeId)
	if err != nil {
		t.Fatalf("reload placeholder order: %v", err)
	}
	if order.Status != mdb.StatusWaitSelect {
		t.Fatalf("order status = %d, want %d", order.Status, mdb.StatusWaitSelect)
	}
	if order.PaymentType != mdb.PaymentTypeGmpay {
		t.Fatalf("placeholder payment_type = %q, want %q", order.PaymentType, mdb.PaymentTypeGmpay)
	}
	if order.Token != "" || order.Network != "" || order.ReceiveAddress != "" || order.ActualAmount != 0 {
		t.Fatalf("placeholder order has chain fields: %+v", order)
	}

	var locks int64
	if err := dao.RuntimeDB.Model(&mdb.TransactionLock{}).Where("trade_id = ?", resp.TradeId).Count(&locks).Error; err != nil {
		t.Fatalf("count transaction locks: %v", err)
	}
	if locks != 0 {
		t.Fatalf("placeholder lock count = %d, want 0", locks)
	}
}

func TestCreateTransactionRejectsPartialTokenNetwork(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	req := newCreateTransactionRequest("order_partial_token_network_1", 1)
	req.Token = ""
	if _, err := CreateTransaction(req, nil); err != constant.ParamsMarshalErr {
		t.Fatalf("missing token error = %v, want %v", err, constant.ParamsMarshalErr)
	}

	req = newCreateTransactionRequest("order_partial_token_network_2", 1)
	req.Network = ""
	if _, err := CreateTransaction(req, nil); err != constant.ParamsMarshalErr {
		t.Fatalf("missing network error = %v, want %v", err, constant.ParamsMarshalErr)
	}
}

func TestCreateTransactionNormalizesEpayPaymentTypeCase(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	req := newCreateTransactionRequest("order_epay_payment_type_1", 1)
	req.Token = ""
	req.Network = ""
	req.PaymentType = "epay"
	resp, err := CreateTransaction(req, nil)
	if err != nil {
		t.Fatalf("create epay-compatible transaction: %v", err)
	}
	order, err := data.GetOrderInfoByTradeId(resp.TradeId)
	if err != nil {
		t.Fatalf("reload order: %v", err)
	}
	if order.PaymentType != mdb.PaymentTypeEpay {
		t.Fatalf("payment_type = %q, want %q", order.PaymentType, mdb.PaymentTypeEpay)
	}
}

func TestCreateTransactionAssignsIncrementedAmountsAndLocks(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add wallet: %v", err)
	}

	resp1, err := CreateTransaction(newCreateTransactionRequest("order_1", 1), nil)
	if err != nil {
		t.Fatalf("create first transaction: %v", err)
	}
	resp2, err := CreateTransaction(newCreateTransactionRequest("order_2", 1), nil)
	if err != nil {
		t.Fatalf("create second transaction: %v", err)
	}

	if got := fmt.Sprintf("%.2f", resp1.ActualAmount); got != "1.00" {
		t.Fatalf("first actual amount = %s, want 1.00", got)
	}
	if got := fmt.Sprintf("%.2f", resp2.ActualAmount); got != "1.01" {
		t.Fatalf("second actual amount = %s, want 1.01", got)
	}
	if resp1.ReceiveAddress != testutil.TronAddress || resp2.ReceiveAddress != testutil.TronAddress {
		t.Fatalf("unexpected receive addresses: %s, %s", resp1.ReceiveAddress, resp2.ReceiveAddress)
	}
	if resp1.Token != "USDT" || resp2.Token != "USDT" {
		t.Fatalf("unexpected tokens: %s, %s", resp1.Token, resp2.Token)
	}

	tradeID1, err := data.GetTradeIdByWalletAddressAndAmountAndToken("tron", resp1.ReceiveAddress, resp1.Token, resp1.ActualAmount)
	if err != nil {
		t.Fatalf("get first runtime lock: %v", err)
	}
	if tradeID1 != resp1.TradeId {
		t.Fatalf("first runtime lock = %s, want %s", tradeID1, resp1.TradeId)
	}

	tradeID2, err := data.GetTradeIdByWalletAddressAndAmountAndToken("tron", resp2.ReceiveAddress, resp2.Token, resp2.ActualAmount)
	if err != nil {
		t.Fatalf("get second runtime lock: %v", err)
	}
	if tradeID2 != resp2.TradeId {
		t.Fatalf("second runtime lock = %s, want %s", tradeID2, resp2.TradeId)
	}
}

func TestCreateTransactionWatchesShuffledWalletBeforeLock(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	orig := shuffleWalletAddresses
	t.Cleanup(func() { shuffleWalletAddresses = orig })
	shuffleWalletAddresses = func(wallets []mdb.WalletAddress) {
		for i, wallet := range wallets {
			if wallet.Address == testutil.SecondTronAddress {
				wallets[0], wallets[i] = wallets[i], wallets[0]
				return
			}
		}
	}

	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add wallet 1: %v", err)
	}
	if _, err := data.AddWalletAddress(testutil.SecondTronAddress); err != nil {
		t.Fatalf("add wallet 2: %v", err)
	}

	previousWatch := AcquirePaymentWatch
	t.Cleanup(func() { AcquirePaymentWatch = previousWatch })
	watchUnavailable := errors.New("subscription unavailable")
	var watchErr error = watchUnavailable
	var watchCalls int
	AcquirePaymentWatch = func(network, address string) (func(), error) {
		watchCalls++
		if network != mdb.NetworkTron || address != testutil.SecondTronAddress {
			t.Fatalf("subscription = %s/%s, want tron/wallet_shuffle_2", network, address)
		}
		owner, err := data.GetTradeIdByWalletAddressAndAmountAndToken(network, address, "USDT", 1)
		if err != nil || owner != "" {
			t.Fatalf("reservation before subscription: owner=%q err=%v", owner, err)
		}
		return nil, watchErr
	}

	req := newCreateTransactionRequest("order_shuffle_1", 1)
	if resp, err := CreateTransaction(req, nil); resp != nil || !errors.Is(err, watchUnavailable) {
		t.Fatalf("failed subscription: response=%v err=%v", resp, err)
	}
	watchErr = nil
	resp, err := CreateTransaction(req, nil)
	if err != nil {
		t.Fatalf("create transaction: %v", err)
	}
	if resp.ReceiveAddress != testutil.SecondTronAddress {
		t.Fatalf("receive address = %s, want wallet_shuffle_2 after shuffle", resp.ReceiveAddress)
	}
	owner, err := data.GetTradeIdByWalletAddressAndAmountAndToken(mdb.NetworkTron, resp.ReceiveAddress, resp.Token, resp.ActualAmount)
	if watchCalls != 2 || err != nil || owner != resp.TradeId {
		t.Fatalf("after retry: subscriptions=%d lock owner=%q want %q err=%v", watchCalls, owner, resp.TradeId, err)
	}
}

func TestCreateTransactionRandomWalletAssignmentUsesMoreThanFirstAddress(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add wallet 1: %v", err)
	}
	if _, err := data.AddWalletAddress(testutil.SecondTronAddress); err != nil {
		t.Fatalf("add wallet 2: %v", err)
	}
	if _, err := data.AddWalletAddress(testutil.ThirdTronAddress); err != nil {
		t.Fatalf("add wallet 3: %v", err)
	}

	seen := map[string]int{}
	for i := 1; i <= 24; i++ {
		resp, err := CreateTransaction(newCreateTransactionRequest(fmt.Sprintf("order_rand_%d", i), float64(i)), nil)
		if err != nil {
			t.Fatalf("create transaction %d: %v", i, err)
		}
		seen[resp.ReceiveAddress]++
	}
	if len(seen) < 2 {
		t.Fatalf("assigned addresses = %v, want more than one wallet", seen)
	}
}

func TestCreateTransactionUsesConfiguredAmountPrecision(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := data.SetSetting(mdb.SettingGroupSystem, mdb.SettingKeyAmountPrecision, "4", mdb.SettingTypeInt); err != nil {
		t.Fatalf("set amount precision: %v", err)
	}
	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add wallet: %v", err)
	}

	resp1, err := CreateTransaction(newCreateTransactionRequest("order_precision_1", 1), nil)
	if err != nil {
		t.Fatalf("create first transaction: %v", err)
	}
	resp2, err := CreateTransaction(newCreateTransactionRequest("order_precision_2", 1), nil)
	if err != nil {
		t.Fatalf("create second transaction: %v", err)
	}

	if got := fmt.Sprintf("%.4f", resp1.ActualAmount); got != "1.0000" {
		t.Fatalf("first actual amount = %s, want 1.0000", got)
	}
	if got := fmt.Sprintf("%.4f", resp2.ActualAmount); got != "1.0001" {
		t.Fatalf("second actual amount = %s, want 1.0001", got)
	}
}

func TestCreateTransactionStoresNormalizedMerchantAmount(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add wallet: %v", err)
	}

	resp, err := CreateTransaction(newCreateTransactionRequest("order_normalized_1", 100.129), nil)
	if err != nil {
		t.Fatalf("create transaction: %v", err)
	}
	if got := fmt.Sprintf("%.2f", resp.Amount); got != "100.13" {
		t.Fatalf("response amount = %s, want 100.13", got)
	}

	order, err := data.GetOrderInfoByTradeId(resp.TradeId)
	if err != nil {
		t.Fatalf("load order: %v", err)
	}
	if got := fmt.Sprintf("%.2f", order.Amount); got != "100.13" {
		t.Fatalf("stored amount = %s, want 100.13", got)
	}
}

func TestCreateTransactionUsesRateAPIWhenForcedSettingIsNotPositive(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	installMockHTTPClient(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/cny.json" {
			t.Fatalf("rate api path = %s, want /cny.json", r.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"cny":{"usdt":0.14635}}`)),
			Request:    r,
		}, nil
	})

	if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"usdt":0}}`, "json"); err != nil {
		t.Fatalf("set rate.forced_rate_list: %v", err)
	}
	if err := data.SetSetting("rate", "rate.api_url", "https://rate.example.test", "string"); err != nil {
		t.Fatalf("set rate.api_url: %v", err)
	}
	if err := data.SetSetting("rate", "rate.mode", config.RateModeAuto, "string"); err != nil {
		t.Fatalf("set rate.mode: %v", err)
	}
	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add wallet: %v", err)
	}

	resp, err := CreateTransaction(newCreateTransactionRequest("order_api_rate_1", 10), nil)
	if err != nil {
		t.Fatalf("create transaction: %v", err)
	}
	if got := fmt.Sprintf("%.2f", resp.ActualAmount); got != "1.46" {
		t.Fatalf("actual amount = %s, want 1.46", got)
	}
}

func TestCreateTransactionUsesDefaultForcedRateWithoutRateAPI(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()
	t.Setenv("API_RATE_URL", "")

	installMockHTTPClient(t, func(r *http.Request) (*http.Response, error) {
		t.Fatalf("rate API should not be called when default rate.forced_rate_list has positive rate")
		return nil, nil
	})

	if err := data.SetSetting("rate", "rate.forced_rate_list", mdb.SettingDefaultRateForcedRateList, "json"); err != nil {
		t.Fatalf("set rate.forced_rate_list: %v", err)
	}
	if err := data.SetSetting("rate", "rate.api_url", "", "string"); err != nil {
		t.Fatalf("clear rate.api_url: %v", err)
	}
	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add tron wallet: %v", err)
	}
	if _, err := data.AddWalletAddressWithNetwork(mdb.NetworkSolana, testutil.SolanaAddress); err != nil {
		t.Fatalf("add solana wallet: %v", err)
	}
	if err := dao.Mdb.Create(&mdb.ChainToken{
		Network:         mdb.NetworkSolana,
		Symbol:          "USDC",
		ContractAddress: "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v",
		Decimals:        6,
		Enabled:         true,
	}).Error; err != nil {
		t.Fatalf("seed solana USDC token: %v", err)
	}

	usdtResp, err := CreateTransaction(newCreateTransactionRequest("order_default_rate_usdt_1", 10), nil)
	if err != nil {
		t.Fatalf("create USDT transaction: %v", err)
	}
	if got := fmt.Sprintf("%.2f", usdtResp.ActualAmount); got != "1.47" {
		t.Fatalf("USDT actual amount = %s, want 1.47", got)
	}

	usdcReq := newCreateTransactionRequest("order_default_rate_usdc_1", 10)
	usdcReq.Network = mdb.NetworkSolana
	usdcReq.Token = "USDC"
	usdcResp, err := CreateTransaction(usdcReq, nil)
	if err != nil {
		t.Fatalf("create USDC transaction: %v", err)
	}
	if got := fmt.Sprintf("%.2f", usdcResp.ActualAmount); got != "1.47" {
		t.Fatalf("USDC actual amount = %s, want 1.47", got)
	}
}

func TestCreateTransactionFailsWhenRateAPIUnavailableAndForcedSettingIsNotPositive(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()
	t.Setenv("API_RATE_URL", "")

	if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"usdt":0}}`, "json"); err != nil {
		t.Fatalf("set rate.forced_rate_list: %v", err)
	}
	if err := data.SetSetting("rate", "rate.api_url", "", "string"); err != nil {
		t.Fatalf("clear rate.api_url: %v", err)
	}
	if err := data.SetSetting("rate", "rate.mode", config.RateModeAuto, "string"); err != nil {
		t.Fatalf("set rate.mode: %v", err)
	}

	_, err := CreateTransaction(newCreateTransactionRequest("order_missing_rate_1", 10), nil)
	if err != constant.RateAmountErr {
		t.Fatalf("create transaction error = %v, want %v", err, constant.RateAmountErr)
	}
}

func TestCreateTransactionNormalizesEvmReceiveAddressToLowercase(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	mixedAddress := "0xA1B2c3D4e5F60718293aBcDeF001122334455667"
	if err := dao.Mdb.Create(&mdb.WalletAddress{
		Network: mdb.NetworkEthereum,
		Address: mixedAddress,
		Status:  mdb.TokenStatusEnable,
	}).Error; err != nil {
		t.Fatalf("seed mixed-case wallet: %v", err)
	}

	req := newCreateTransactionRequest("order_evm_1", 1)
	req.Network = mdb.NetworkEthereum

	resp, err := CreateTransaction(req, nil)
	if err != nil {
		t.Fatalf("create transaction: %v", err)
	}

	expectedAddress := strings.ToLower(mixedAddress)
	if resp.ReceiveAddress != expectedAddress {
		t.Fatalf("receive address = %q, want %q", resp.ReceiveAddress, expectedAddress)
	}

	order, err := data.GetOrderInfoByTradeId(resp.TradeId)
	if err != nil {
		t.Fatalf("load order: %v", err)
	}
	if order.ReceiveAddress != expectedAddress {
		t.Fatalf("stored order address = %q, want %q", order.ReceiveAddress, expectedAddress)
	}

	tradeID, err := data.GetTradeIdByWalletAddressAndAmountAndToken(mdb.NetworkEthereum, strings.ToUpper(mixedAddress), resp.Token, resp.ActualAmount)
	if err != nil {
		t.Fatalf("lookup runtime lock: %v", err)
	}
	if tradeID != resp.TradeId {
		t.Fatalf("runtime lock trade_id = %q, want %q", tradeID, resp.TradeId)
	}
}

func TestCreateTransactionCreatesTonOrderAndRawLock(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"ton":0.5}}`, "json"); err != nil {
		t.Fatalf("set forced rate: %v", err)
	}
	addr := address.MustParseAddr("EQC6KV4zs8TJtSZapOrRFmqSkxzpq-oSCoxekQRKElf4nC1I")
	wallet, err := data.AddWalletAddressWithNetwork(mdb.NetworkTon, addr.StringRaw())
	if err != nil {
		t.Fatalf("add ton wallet: %v", err)
	}

	req := newCreateTransactionRequest("order_ton_native_1", 10)
	req.Network = mdb.NetworkTon
	req.Token = "TON"

	resp, err := CreateTransaction(req, nil)
	if err != nil {
		t.Fatalf("create TON transaction: %v", err)
	}
	if resp.ReceiveAddress != wallet.Address {
		t.Fatalf("receive address = %q, want %q", resp.ReceiveAddress, wallet.Address)
	}
	if resp.Token != "TON" {
		t.Fatalf("token = %q, want TON", resp.Token)
	}
	if got := fmt.Sprintf("%.2f", resp.ActualAmount); got != "5.00" {
		t.Fatalf("actual amount = %s, want 5.00", got)
	}

	tradeID, err := data.GetTradeIdByWalletAddressAndAmountAndToken(mdb.NetworkTon, addr.StringRaw(), "TON", resp.ActualAmount)
	if err != nil {
		t.Fatalf("lookup ton runtime lock: %v", err)
	}
	if tradeID != resp.TradeId {
		t.Fatalf("runtime lock trade_id = %q, want %q", tradeID, resp.TradeId)
	}
}

func TestCreateTransactionCreatesTonOrderWithConfiguredPrecision(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := data.SetSetting(mdb.SettingGroupSystem, mdb.SettingKeyAmountPrecision, "4", mdb.SettingTypeInt); err != nil {
		t.Fatalf("set amount precision: %v", err)
	}
	if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"ton":0.12345}}`, "json"); err != nil {
		t.Fatalf("set forced rate: %v", err)
	}
	addr := address.MustParseAddr("EQC6KV4zs8TJtSZapOrRFmqSkxzpq-oSCoxekQRKElf4nC1I")
	if _, err := data.AddWalletAddressWithNetwork(mdb.NetworkTon, addr.StringRaw()); err != nil {
		t.Fatalf("add ton wallet: %v", err)
	}

	req := newCreateTransactionRequest("order_ton_precision_1", 10)
	req.Network = mdb.NetworkTon
	req.Token = "TON"
	resp, err := CreateTransaction(req, nil)
	if err != nil {
		t.Fatalf("create TON transaction: %v", err)
	}
	if got := fmt.Sprintf("%.4f", resp.ActualAmount); got != "1.2345" {
		t.Fatalf("actual amount = %s, want 1.2345", got)
	}
	tradeID, err := data.GetTradeIdByWalletAddressAndAmountAndToken(mdb.NetworkTon, addr.Bounce(true).String(), "TON", 1.2345)
	if err != nil {
		t.Fatalf("lookup ton runtime lock: %v", err)
	}
	if tradeID != resp.TradeId {
		t.Fatalf("runtime lock trade_id = %q, want %q", tradeID, resp.TradeId)
	}
}

func TestCreateTransactionRejectsUnsupportedTonToken(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	req := newCreateTransactionRequest("order_ton_gram_1", 10)
	req.Network = mdb.NetworkTon
	req.Token = "GRAM"

	_, err := CreateTransaction(req, nil)
	if err != constant.SupportedAssetNotFound {
		t.Fatalf("create unsupported TON token error = %v, want %v", err, constant.SupportedAssetNotFound)
	}
}

func TestCreateTransactionRejectsDisabledTonTokenBeforeRate(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := dao.Mdb.Model(&mdb.ChainToken{}).
		Where("network = ? AND symbol = ?", mdb.NetworkTon, "TON").
		Update("enabled", false).Error; err != nil {
		t.Fatalf("disable TON token: %v", err)
	}
	req := newCreateTransactionRequest("order_ton_disabled_1", 10)
	req.Network = mdb.NetworkTon
	req.Token = "TON"

	_, err := CreateTransaction(req, nil)
	if err != constant.SupportedAssetNotFound {
		t.Fatalf("create disabled TON token error = %v, want %v", err, constant.SupportedAssetNotFound)
	}
}

func TestCreateTransactionRejectsEnabledMisconfiguredAptosUSDT(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := dao.Mdb.Create(&mdb.Chain{Network: mdb.NetworkAptos, Enabled: true}).Error; err != nil {
		t.Fatalf("create aptos chain: %v", err)
	}
	if err := dao.Mdb.Create(&mdb.ChainToken{
		Network:         mdb.NetworkAptos,
		Symbol:          "USDT",
		ContractAddress: "",
		Decimals:        6,
		Enabled:         true,
	}).Error; err != nil {
		t.Fatalf("create aptos usdt token: %v", err)
	}

	req := newCreateTransactionRequest("order_aptos_misconfigured_usdt_1", 10)
	req.Network = mdb.NetworkAptos
	req.Token = "USDT"

	_, err := CreateTransaction(req, nil)
	if err != constant.SupportedAssetNotFound {
		t.Fatalf("create misconfigured Aptos USDT error = %v, want %v", err, constant.SupportedAssetNotFound)
	}
}

func TestEnsureEnabledOrderAssetAllowsConfiguredAptosCustomToken(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := dao.Mdb.Create(&mdb.ChainToken{
		Network:         mdb.NetworkAptos,
		Symbol:          "MOVEUSD",
		ContractAddress: "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Decimals:        6,
		Enabled:         true,
	}).Error; err != nil {
		t.Fatalf("create aptos custom token: %v", err)
	}

	token, err := ensureEnabledOrderAsset(mdb.NetworkAptos, "MOVEUSD")
	if err != nil {
		t.Fatalf("ensureEnabledOrderAsset(): %v", err)
	}
	if token.Symbol != "MOVEUSD" {
		t.Fatalf("token symbol = %q, want MOVEUSD", token.Symbol)
	}
}

func TestCreateTransactionSupportedTonTokenWithoutRateReturnsRateError(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"ton":0}}`, "json"); err != nil {
		t.Fatalf("set forced rate: %v", err)
	}
	if err := data.SetSetting("rate", "rate.api_url", "", "string"); err != nil {
		t.Fatalf("clear rate api url: %v", err)
	}
	req := newCreateTransactionRequest("order_ton_missing_rate_1", 10)
	req.Network = mdb.NetworkTon
	req.Token = "TON"

	_, err := CreateTransaction(req, nil)
	if err != constant.RateAmountErr {
		t.Fatalf("create TON without rate error = %v, want %v", err, constant.RateAmountErr)
	}
}

func TestSwitchNetworkCreatesTonSubOrderAndRawLock(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"usdt":0.1,"ton":0.5}}`, "json"); err != nil {
		t.Fatalf("set forced rate: %v", err)
	}
	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add tron wallet: %v", err)
	}
	addr := address.MustParseAddr("EQC6KV4zs8TJtSZapOrRFmqSkxzpq-oSCoxekQRKElf4nC1I")
	wallet, err := data.AddWalletAddressWithNetwork(mdb.NetworkTon, addr.StringRaw())
	if err != nil {
		t.Fatalf("add ton wallet: %v", err)
	}

	parentReq := newCreateTransactionRequest("order_switch_ton_1", 10)
	parentReq.Network = mdb.NetworkTron
	parentResp, err := CreateTransaction(parentReq, nil)
	if err != nil {
		t.Fatalf("create parent transaction: %v", err)
	}

	subResp, err := SwitchNetwork(&request.SwitchNetworkRequest{
		TradeId: parentResp.TradeId,
		Token:   "TON",
		Network: mdb.NetworkTon,
	})
	if err != nil {
		t.Fatalf("switch to TON: %v", err)
	}
	if subResp.Network != mdb.NetworkTon || subResp.Token != "TON" {
		t.Fatalf("sub order network/token = %s/%s, want ton/TON", subResp.Network, subResp.Token)
	}
	if subResp.ReceiveAddress != wallet.Address {
		t.Fatalf("sub order receive address = %q, want %q", subResp.ReceiveAddress, wallet.Address)
	}
	if got := fmt.Sprintf("%.2f", subResp.ActualAmount); got != "5.00" {
		t.Fatalf("sub order actual amount = %s, want 5.00", got)
	}
	tradeID, err := data.GetTradeIdByWalletAddressAndAmountAndToken(mdb.NetworkTon, addr.StringRaw(), "TON", subResp.ActualAmount)
	if err != nil {
		t.Fatalf("lookup TON sub-order lock: %v", err)
	}
	if tradeID != subResp.TradeId {
		t.Fatalf("TON sub-order lock trade_id = %q, want %q", tradeID, subResp.TradeId)
	}
}

func TestSwitchNetworkCompletesWaitSelectPlaceholderInPlace(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"usdt":0.1}}`, "json"); err != nil {
		t.Fatalf("set forced rate: %v", err)
	}
	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add tron wallet: %v", err)
	}

	req := newCreateTransactionRequest("order_wait_select_switch_1", 10)
	req.Token = ""
	req.Network = ""
	parentResp, err := CreateTransaction(req, nil)
	if err != nil {
		t.Fatalf("create placeholder: %v", err)
	}
	if parentResp.Status != mdb.StatusWaitSelect {
		t.Fatalf("parent response status = %d, want %d", parentResp.Status, mdb.StatusWaitSelect)
	}

	switched, err := SwitchNetwork(&request.SwitchNetworkRequest{
		TradeId: parentResp.TradeId,
		Token:   "USDT",
		Network: mdb.NetworkTron,
	})
	if err != nil {
		t.Fatalf("switch placeholder to tron/usdt: %v", err)
	}
	if switched.TradeId != parentResp.TradeId {
		t.Fatalf("switch returned trade_id = %q, want parent %q", switched.TradeId, parentResp.TradeId)
	}
	if switched.Status != mdb.StatusWaitPay {
		t.Fatalf("switch status = %d, want %d", switched.Status, mdb.StatusWaitPay)
	}
	if switched.IsSelected {
		t.Fatal("switch is_selected = true, want false")
	}
	if switched.PaymentUrl != "" {
		t.Fatalf("switch payment_url = %q, want empty for unselected chain parent", switched.PaymentUrl)
	}
	if switched.Token != "USDT" || switched.Network != mdb.NetworkTron || switched.ReceiveAddress != testutil.TronAddress {
		t.Fatalf("switch chain fields = token %q network %q address %q", switched.Token, switched.Network, switched.ReceiveAddress)
	}
	if got := fmt.Sprintf("%.2f", switched.ActualAmount); got != "1.00" {
		t.Fatalf("switch actual amount = %s, want 1.00", got)
	}

	parent, err := data.GetOrderInfoByTradeId(parentResp.TradeId)
	if err != nil {
		t.Fatalf("reload parent: %v", err)
	}
	if parent.Status != mdb.StatusWaitPay || parent.ParentTradeId != "" {
		t.Fatalf("parent status/parent_trade_id = %d/%q", parent.Status, parent.ParentTradeId)
	}
	if parent.IsSelected {
		t.Fatal("parent is_selected = true, want false")
	}
	if parent.PaymentType != mdb.PaymentTypeGmpay {
		t.Fatalf("parent payment_type = %q, want %q", parent.PaymentType, mdb.PaymentTypeGmpay)
	}
	count, err := data.CountActiveSubOrders(parent.TradeId)
	if err != nil {
		t.Fatalf("count sub orders: %v", err)
	}
	if count != 0 {
		t.Fatalf("active sub-order count = %d, want 0", count)
	}
	lockTradeID, err := data.GetTradeIdByWalletAddressAndAmountAndToken(mdb.NetworkTron, parent.ReceiveAddress, parent.Token, parent.ActualAmount)
	if err != nil {
		t.Fatalf("lookup parent lock: %v", err)
	}
	if lockTradeID != parent.TradeId {
		t.Fatalf("parent lock trade_id = %q, want %q", lockTradeID, parent.TradeId)
	}
}

func TestSwitchNetworkAfterWaitSelectCompletionUsesExistingSubOrderFlow(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"usdt":0.1}}`, "json"); err != nil {
		t.Fatalf("set forced rate: %v", err)
	}
	if _, err := data.AddWalletAddress(testutil.SecondTronAddress); err != nil {
		t.Fatalf("add tron wallet: %v", err)
	}
	if _, err := data.AddWalletAddressWithNetwork(mdb.NetworkEthereum, "0xA1B2c3D4e5F60718293aBcDeF001122334455668"); err != nil {
		t.Fatalf("add ethereum wallet: %v", err)
	}

	req := newCreateTransactionRequest("order_wait_select_reswitch_1", 10)
	req.Token = ""
	req.Network = ""
	parentResp, err := CreateTransaction(req, nil)
	if err != nil {
		t.Fatalf("create placeholder: %v", err)
	}
	first, err := SwitchNetwork(&request.SwitchNetworkRequest{
		TradeId: parentResp.TradeId,
		Token:   "USDT",
		Network: mdb.NetworkTron,
	})
	if err != nil {
		t.Fatalf("first switch: %v", err)
	}

	second, err := SwitchNetwork(&request.SwitchNetworkRequest{
		TradeId: parentResp.TradeId,
		Token:   "USDT",
		Network: mdb.NetworkEthereum,
	})
	if err != nil {
		t.Fatalf("second switch: %v", err)
	}
	if second.TradeId == first.TradeId {
		t.Fatalf("second switch trade_id = parent %q, want sub-order", second.TradeId)
	}
	if second.Network != mdb.NetworkEthereum || second.Token != "USDT" {
		t.Fatalf("second switch token/network = %s/%s", second.Token, second.Network)
	}
	count, err := data.CountActiveSubOrders(parentResp.TradeId)
	if err != nil {
		t.Fatalf("count active sub orders: %v", err)
	}
	if count != 1 {
		t.Fatalf("active sub-order count = %d, want 1", count)
	}

	_, err = SwitchNetwork(&request.SwitchNetworkRequest{
		TradeId: parentResp.TradeId,
		Token:   "USDT",
		Network: mdb.NetworkBsc,
	})
	if err != constant.SubOrderLimitExceeded {
		t.Fatalf("third switch error = %v, want %v", err, constant.SubOrderLimitExceeded)
	}
}

func TestSwitchNetworkRejectsUnsupportedTonToken(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"usdt":0.1}}`, "json"); err != nil {
		t.Fatalf("set forced rate: %v", err)
	}
	if _, err := data.AddWalletAddress(testutil.SecondTronAddress); err != nil {
		t.Fatalf("add tron wallet: %v", err)
	}
	parentResp, err := CreateTransaction(newCreateTransactionRequest("order_switch_gram_1", 10), nil)
	if err != nil {
		t.Fatalf("create parent transaction: %v", err)
	}

	_, err = SwitchNetwork(&request.SwitchNetworkRequest{
		TradeId: parentResp.TradeId,
		Token:   "GRAM",
		Network: mdb.NetworkTon,
	})
	if err != constant.SupportedAssetNotFound {
		t.Fatalf("switch unsupported TON token error = %v, want %v", err, constant.SupportedAssetNotFound)
	}
}

func TestTonCreditQueuesConfirmationAndKeepsReservation(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"ton":0.5}}`, "json"); err != nil {
		t.Fatalf("set forced rate: %v", err)
	}
	addr := address.MustParseAddr("EQC6KV4zs8TJtSZapOrRFmqSkxzpq-oSCoxekQRKElf4nC1I")
	if _, err := data.AddWalletAddressWithNetwork(mdb.NetworkTon, addr.StringRaw()); err != nil {
		t.Fatalf("add ton wallet: %v", err)
	}
	req := newCreateTransactionRequest("order_ton_process_1", 10)
	req.Network = mdb.NetworkTon
	req.Token = "TON"
	resp, err := CreateTransaction(req, nil)
	if err != nil {
		t.Fatalf("create TON transaction: %v", err)
	}

	transfer := &TonObservedTransfer{
		ReceiveAddress: resp.ReceiveAddress,
		Token:          mdb.ChainToken{BaseModel: mdb.BaseModel{ID: 1}, Network: mdb.NetworkTon, Symbol: "TON", Decimals: 9, Enabled: true},
		RawAmount:      big.NewInt(5_000_000_000),
		Amount:         resp.ActualAmount,
		BlockTimeMs:    time.Now().Add(time.Second).UnixMilli(),
		LT:             100,
		TxHashHex:      strings.Repeat("1", 64),
		BlockID:        TonCanonicalBlockTransactionID(addr.StringRaw(), 100, strings.Repeat("1", 64)),
	}
	queueTestTonCredit(t, transfer)

	order, err := data.GetOrderInfoByTradeId(resp.TradeId)
	if err != nil {
		t.Fatalf("reload order: %v", err)
	}
	if order.Status != mdb.StatusConfirming {
		t.Fatalf("order status = %d, want %d", order.Status, mdb.StatusConfirming)
	}
	if order.BlockTransactionId != "" {
		t.Fatalf("block transaction id = %q, want empty", order.BlockTransactionId)
	}
	lock, err := data.GetTradeIdByWalletAddressAndAmountAndToken(mdb.NetworkTon, addr.StringRaw(), "TON", resp.ActualAmount)
	if err != nil {
		t.Fatalf("lookup ton lock: %v", err)
	}
	if lock != resp.TradeId {
		t.Fatalf("TON reservation owner changed: %s", lock)
	}
}

func TestJettonCreditQueuesUSDTOrder(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"usdt":0.1}}`, "json"); err != nil {
		t.Fatalf("set forced rate: %v", err)
	}
	addr := address.MustParseAddr("EQC6KV4zs8TJtSZapOrRFmqSkxzpq-oSCoxekQRKElf4nC1I")
	if _, err := data.AddWalletAddressWithNetwork(mdb.NetworkTon, addr.StringRaw()); err != nil {
		t.Fatalf("add ton wallet: %v", err)
	}
	req := newCreateTransactionRequest("order_ton_usdt_process_1", 10)
	req.Network = mdb.NetworkTon
	req.Token = "USDT"
	resp, err := CreateTransaction(req, nil)
	if err != nil {
		t.Fatalf("create TON USDT transaction: %v", err)
	}

	transfer := &TonObservedTransfer{
		ReceiveAddress: resp.ReceiveAddress,
		Token:          mdb.ChainToken{BaseModel: mdb.BaseModel{ID: 2}, Network: mdb.NetworkTon, Symbol: "USDT", Decimals: 6, Enabled: true},
		RawAmount:      big.NewInt(1_000_000),
		Amount:         resp.ActualAmount,
		BlockTimeMs:    time.Now().Add(time.Second).UnixMilli(),
		LT:             110,
		TxHashHex:      strings.Repeat("4", 64),
		BlockID:        TonCanonicalBlockTransactionID(addr.StringRaw(), 110, strings.Repeat("4", 64)),
	}
	queueTestTonCredit(t, transfer)

	order, err := data.GetOrderInfoByTradeId(resp.TradeId)
	if err != nil {
		t.Fatalf("reload order: %v", err)
	}
	if order.Status != mdb.StatusConfirming {
		t.Fatalf("order status = %d, want %d", order.Status, mdb.StatusConfirming)
	}
	if order.BlockTransactionId != "" {
		t.Fatalf("block transaction id = %q, want empty", order.BlockTransactionId)
	}
	lock, err := data.GetTradeIdByWalletAddressAndAmountAndToken(mdb.NetworkTon, addr.StringRaw(), "USDT", resp.ActualAmount)
	if err != nil {
		t.Fatalf("lookup TON USDT lock: %v", err)
	}
	if lock != resp.TradeId {
		t.Fatalf("TON USDT reservation owner changed: %s", lock)
	}
}

func TestTonCreditSkipsTransfersBeforeOrderCreation(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"ton":0.5}}`, "json"); err != nil {
		t.Fatalf("set forced rate: %v", err)
	}
	addr := address.MustParseAddr("EQC6KV4zs8TJtSZapOrRFmqSkxzpq-oSCoxekQRKElf4nC1I")
	if _, err := data.AddWalletAddressWithNetwork(mdb.NetworkTon, addr.StringRaw()); err != nil {
		t.Fatalf("add ton wallet: %v", err)
	}
	req := newCreateTransactionRequest("order_ton_old_transfer_1", 10)
	req.Network = mdb.NetworkTon
	req.Token = "TON"
	resp, err := CreateTransaction(req, nil)
	if err != nil {
		t.Fatalf("create TON transaction: %v", err)
	}
	order, err := data.GetOrderInfoByTradeId(resp.TradeId)
	if err != nil {
		t.Fatalf("load order: %v", err)
	}

	queueTestTonCredit(t, &TonObservedTransfer{
		ReceiveAddress: resp.ReceiveAddress,
		Token:          mdb.ChainToken{BaseModel: mdb.BaseModel{ID: 1}, Network: mdb.NetworkTon, Symbol: "TON", Decimals: 9, Enabled: true},
		RawAmount:      big.NewInt(5_000_000_000),
		Amount:         resp.ActualAmount,
		BlockTimeMs:    order.CreatedAt.TimestampMilli() - 1,
		LT:             101,
		TxHashHex:      strings.Repeat("2", 64),
		BlockID:        TonCanonicalBlockTransactionID(addr.StringRaw(), 101, strings.Repeat("2", 64)),
	})

	order, err = data.GetOrderInfoByTradeId(resp.TradeId)
	if err != nil {
		t.Fatalf("reload order: %v", err)
	}
	if order.Status != mdb.StatusWaitPay {
		t.Fatalf("order status = %d, want wait-pay", order.Status)
	}
	if order.BlockTransactionId != "" {
		t.Fatalf("old transfer set block transaction id = %q", order.BlockTransactionId)
	}
}

func TestTonCreditConfirmsParentAndChildTogether(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"usdt":0.1,"ton":0.5}}`, "json"); err != nil {
		t.Fatalf("set forced rate: %v", err)
	}
	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add tron wallet: %v", err)
	}
	addr := address.MustParseAddr("EQC6KV4zs8TJtSZapOrRFmqSkxzpq-oSCoxekQRKElf4nC1I")
	if _, err := data.AddWalletAddressWithNetwork(mdb.NetworkTon, addr.StringRaw()); err != nil {
		t.Fatalf("add ton wallet: %v", err)
	}

	parentReq := newCreateTransactionRequest("order_ton_sub_parent_1", 10)
	parentReq.Network = mdb.NetworkTron
	parentResp, err := CreateTransaction(parentReq, nil)
	if err != nil {
		t.Fatalf("create parent order: %v", err)
	}
	subResp, err := SwitchNetwork(&request.SwitchNetworkRequest{
		TradeId: parentResp.TradeId,
		Token:   "TON",
		Network: mdb.NetworkTon,
	})
	if err != nil {
		t.Fatalf("switch to TON: %v", err)
	}

	queueTestTonCredit(t, &TonObservedTransfer{
		ReceiveAddress: subResp.ReceiveAddress,
		Token:          mdb.ChainToken{BaseModel: mdb.BaseModel{ID: 1}, Network: mdb.NetworkTon, Symbol: "TON", Decimals: 9, Enabled: true},
		RawAmount:      big.NewInt(5_000_000_000),
		Amount:         subResp.ActualAmount,
		BlockTimeMs:    time.Now().Add(time.Second).UnixMilli(),
		LT:             102,
		TxHashHex:      strings.Repeat("3", 64),
		BlockID:        TonCanonicalBlockTransactionID(addr.StringRaw(), 102, strings.Repeat("3", 64)),
	})

	parent, err := data.GetOrderInfoByTradeId(parentResp.TradeId)
	if err != nil {
		t.Fatalf("reload parent order: %v", err)
	}
	if parent.Status != mdb.StatusConfirming {
		t.Fatalf("parent status = %d, want confirming", parent.Status)
	}
	sub, err := data.GetOrderInfoByTradeId(subResp.TradeId)
	if err != nil {
		t.Fatalf("reload sub order: %v", err)
	}
	if sub.Status != mdb.StatusConfirming {
		t.Fatalf("sub status = %d, want confirming", sub.Status)
	}
	parentLock, err := data.GetTradeIdByWalletAddressAndAmountAndToken(mdb.NetworkTron, parentResp.ReceiveAddress, parentResp.Token, parentResp.ActualAmount)
	if err != nil {
		t.Fatalf("lookup parent lock: %v", err)
	}
	if parentLock != parentResp.TradeId {
		t.Fatalf("parent reservation owner changed: %s", parentLock)
	}
	subLock, err := data.GetTradeIdByWalletAddressAndAmountAndToken(mdb.NetworkTon, addr.StringRaw(), "TON", subResp.ActualAmount)
	if err != nil {
		t.Fatalf("lookup sub lock: %v", err)
	}
	if subLock != subResp.TradeId {
		t.Fatalf("TON sub-order reservation owner changed: %s", subLock)
	}
}

func TestOrderProcessingMarksPaidAndReleasesLock(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add wallet: %v", err)
	}

	resp, err := CreateTransaction(newCreateTransactionRequest("order_1", 1), nil)
	if err != nil {
		t.Fatalf("create transaction: %v", err)
	}

	err = OrderProcessing(&request.OrderProcessingRequest{
		ReceiveAddress:     resp.ReceiveAddress,
		Token:              resp.Token,
		Network:            "tron",
		TradeId:            resp.TradeId,
		Amount:             resp.ActualAmount,
		BlockTransactionId: "block_1",
	})
	if err != nil {
		t.Fatalf("order processing: %v", err)
	}

	order, err := data.GetOrderInfoByTradeId(resp.TradeId)
	if err != nil {
		t.Fatalf("get order by trade id: %v", err)
	}
	if order.Status != mdb.StatusPaySuccess {
		t.Fatalf("order status = %d, want %d", order.Status, mdb.StatusPaySuccess)
	}
	if order.CallBackConfirm != mdb.CallBackConfirmNo {
		t.Fatalf("callback confirm = %d, want %d", order.CallBackConfirm, mdb.CallBackConfirmNo)
	}
	if order.BlockTransactionId != "block_1" {
		t.Fatalf("block transaction id = %s, want block_1", order.BlockTransactionId)
	}

	tradeID, err := data.GetTradeIdByWalletAddressAndAmountAndToken("tron", resp.ReceiveAddress, resp.Token, resp.ActualAmount)
	if err != nil {
		t.Fatalf("get runtime lock after processing: %v", err)
	}
	if tradeID != "" {
		t.Fatalf("runtime lock still exists: %s", tradeID)
	}
}

func TestOrderProcessingRejectsDuplicateBlockForSameOrder(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add wallet: %v", err)
	}

	resp, err := CreateTransaction(newCreateTransactionRequest("order_1", 1), nil)
	if err != nil {
		t.Fatalf("create transaction: %v", err)
	}

	req := &request.OrderProcessingRequest{
		ReceiveAddress:     resp.ReceiveAddress,
		Token:              resp.Token,
		Network:            "tron",
		TradeId:            resp.TradeId,
		Amount:             resp.ActualAmount,
		BlockTransactionId: "block_1",
	}
	if err = OrderProcessing(req); err != nil {
		t.Fatalf("first order processing: %v", err)
	}

	err = OrderProcessing(req)
	if err != constant.OrderBlockAlreadyProcess {
		t.Fatalf("second order processing error = %v, want %v", err, constant.OrderBlockAlreadyProcess)
	}

	order, err := data.GetOrderInfoByTradeId(resp.TradeId)
	if err != nil {
		t.Fatalf("reload order after duplicate block: %v", err)
	}
	if order.Status != mdb.StatusPaySuccess {
		t.Fatalf("order status after duplicate block = %d, want %d", order.Status, mdb.StatusPaySuccess)
	}
	if order.BlockTransactionId != "block_1" {
		t.Fatalf("order block transaction id after duplicate block = %s, want block_1", order.BlockTransactionId)
	}
}

func TestOrderProcessingDoesNotReviveExpiredOrder(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add wallet: %v", err)
	}

	resp, err := CreateTransaction(newCreateTransactionRequest("order_1", 1), nil)
	if err != nil {
		t.Fatalf("create transaction: %v", err)
	}

	if err = dao.Mdb.Model(&mdb.Orders{}).
		Where("trade_id = ?", resp.TradeId).
		Update("status", mdb.StatusExpired).Error; err != nil {
		t.Fatalf("force order expired: %v", err)
	}

	err = OrderProcessing(&request.OrderProcessingRequest{
		ReceiveAddress:     resp.ReceiveAddress,
		Token:              resp.Token,
		Network:            "tron",
		TradeId:            resp.TradeId,
		Amount:             resp.ActualAmount,
		BlockTransactionId: "block_expired",
	})
	if err != constant.OrderStatusConflict {
		t.Fatalf("order processing error = %v, want %v", err, constant.OrderStatusConflict)
	}

	order, err := data.GetOrderInfoByTradeId(resp.TradeId)
	if err != nil {
		t.Fatalf("reload expired order: %v", err)
	}
	if order.Status != mdb.StatusExpired {
		t.Fatalf("expired order status = %d, want %d", order.Status, mdb.StatusExpired)
	}
	if order.BlockTransactionId != "" {
		t.Fatalf("expired order block transaction id = %s, want empty", order.BlockTransactionId)
	}
}

func TestOrderProcessingOnlyOneOrderClaimsABlockTransaction(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add wallet: %v", err)
	}
	if _, err := data.AddWalletAddress(testutil.SecondTronAddress); err != nil {
		t.Fatalf("add wallet: %v", err)
	}

	resp1, err := CreateTransaction(newCreateTransactionRequest("order_1", 1), nil)
	if err != nil {
		t.Fatalf("create first transaction: %v", err)
	}
	resp2, err := CreateTransaction(newCreateTransactionRequest("order_2", 2), nil)
	if err != nil {
		t.Fatalf("create second transaction: %v", err)
	}

	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, tc := range []struct {
		address string
		token   string
		tradeID string
		amount  float64
	}{
		{address: resp1.ReceiveAddress, token: resp1.Token, tradeID: resp1.TradeId, amount: resp1.ActualAmount},
		{address: resp2.ReceiveAddress, token: resp2.Token, tradeID: resp2.TradeId, amount: resp2.ActualAmount},
	} {
		wg.Add(1)
		go func(address, token, tradeID string, amount float64) {
			defer wg.Done()
			<-start
			errs <- OrderProcessing(&request.OrderProcessingRequest{
				ReceiveAddress:     address,
				Token:              token,
				Network:            "tron",
				TradeId:            tradeID,
				Amount:             amount,
				BlockTransactionId: "shared_block",
			})
		}(tc.address, tc.token, tc.tradeID, tc.amount)
	}

	close(start)
	wg.Wait()
	close(errs)

	var successCount int
	var duplicateCount int
	for err := range errs {
		switch err {
		case nil:
			successCount++
		case constant.OrderBlockAlreadyProcess:
			duplicateCount++
		default:
			t.Fatalf("unexpected order processing error: %v", err)
		}
	}
	if successCount != 1 || duplicateCount != 1 {
		t.Fatalf("success=%d duplicate=%d, want 1 and 1", successCount, duplicateCount)
	}

	orders := []struct {
		tradeID string
	}{
		{tradeID: resp1.TradeId},
		{tradeID: resp2.TradeId},
	}
	var paidCount int
	var pendingCount int
	for _, item := range orders {
		order, err := data.GetOrderInfoByTradeId(item.tradeID)
		if err != nil {
			t.Fatalf("reload order %s: %v", item.tradeID, err)
		}
		switch order.Status {
		case mdb.StatusPaySuccess:
			paidCount++
			if order.BlockTransactionId != "shared_block" {
				t.Fatalf("paid order block transaction id = %s, want shared_block", order.BlockTransactionId)
			}
		case mdb.StatusWaitPay:
			pendingCount++
			if order.BlockTransactionId != "" {
				t.Fatalf("pending order block transaction id = %s, want empty", order.BlockTransactionId)
			}
		default:
			t.Fatalf("unexpected order status for %s: %d", item.tradeID, order.Status)
		}
	}
	if paidCount != 1 || pendingCount != 1 {
		t.Fatalf("paid=%d pending=%d, want 1 and 1", paidCount, pendingCount)
	}
}

func TestOrderProcessingSubOrderReturnsErrorWhenParentNotWaitPay(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add tron wallet: %v", err)
	}
	if _, err := data.AddWalletAddressWithNetwork(mdb.NetworkEthereum, "0xA1B2c3D4e5F60718293aBcDeF001122334455667"); err != nil {
		t.Fatalf("add ethereum wallet: %v", err)
	}

	parentReq := newCreateTransactionRequest("order_parent_for_sub", 1)
	parentReq.Network = mdb.NetworkTron
	parentResp, err := CreateTransaction(parentReq, nil)
	if err != nil {
		t.Fatalf("create parent order: %v", err)
	}

	subResp, err := SwitchNetwork(&request.SwitchNetworkRequest{
		TradeId: parentResp.TradeId,
		Token:   "usdt",
		Network: mdb.NetworkEthereum,
	})
	if err != nil {
		t.Fatalf("switch network create sub-order: %v", err)
	}

	if err := dao.Mdb.Model(&mdb.Orders{}).
		Where("trade_id = ?", parentResp.TradeId).
		Update("status", mdb.StatusExpired).Error; err != nil {
		t.Fatalf("force parent expired: %v", err)
	}

	err = OrderProcessing(&request.OrderProcessingRequest{
		ReceiveAddress:     subResp.ReceiveAddress,
		Token:              strings.ToUpper(subResp.Token),
		Network:            strings.ToLower(subResp.Network),
		TradeId:            subResp.TradeId,
		Amount:             subResp.ActualAmount,
		BlockTransactionId: "block_sub_parent_not_wait",
	})
	if err == nil {
		t.Fatal("expected error when parent order is not wait-pay")
	}
}

func TestOrderProcessingSubOrderReturnsErrorWhenParentMissing(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add tron wallet: %v", err)
	}
	if _, err := data.AddWalletAddressWithNetwork(mdb.NetworkEthereum, "0xA1B2c3D4e5F60718293aBcDeF001122334455667"); err != nil {
		t.Fatalf("add ethereum wallet: %v", err)
	}

	parentReq := newCreateTransactionRequest("order_parent_missing", 1)
	parentReq.Network = mdb.NetworkTron
	parentResp, err := CreateTransaction(parentReq, nil)
	if err != nil {
		t.Fatalf("create parent order: %v", err)
	}

	subResp, err := SwitchNetwork(&request.SwitchNetworkRequest{
		TradeId: parentResp.TradeId,
		Token:   "usdt",
		Network: mdb.NetworkEthereum,
	})
	if err != nil {
		t.Fatalf("switch network create sub-order: %v", err)
	}

	if err := dao.Mdb.Where("trade_id = ?", parentResp.TradeId).Delete(&mdb.Orders{}).Error; err != nil {
		t.Fatalf("delete parent order: %v", err)
	}

	err = OrderProcessing(&request.OrderProcessingRequest{
		ReceiveAddress:     subResp.ReceiveAddress,
		Token:              strings.ToUpper(subResp.Token),
		Network:            strings.ToLower(subResp.Network),
		TradeId:            subResp.TradeId,
		Amount:             subResp.ActualAmount,
		BlockTransactionId: "block_sub_parent_missing",
	})
	if err == nil {
		t.Fatal("expected error when parent order is missing")
	}
}

// TestOrderProcessingSubOrderPaidParentKeepsOwnFields verifies the new behavior:
// when a sub-order is paid, the parent order is marked as paid but its own
// block_transaction_id, actual_amount, and receive_address are NOT overwritten.
// The sub-order's primary-key ID is recorded in the parent's pay_by_sub_id field.
// Also verifies: parent callback_confirm=No (callback queued), sub-order callback_confirm=Ok.
func TestOrderProcessingSubOrderPaidParentKeepsOwnFields(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add tron wallet: %v", err)
	}
	if _, err := data.AddWalletAddressWithNetwork(mdb.NetworkEthereum, "0xA1B2c3D4e5F60718293aBcDeF001122334455667"); err != nil {
		t.Fatalf("add ethereum wallet: %v", err)
	}

	parentReq := newCreateTransactionRequest("order_sub_pay_test", 1)
	parentReq.Network = mdb.NetworkTron
	parentResp, err := CreateTransaction(parentReq, nil)
	if err != nil {
		t.Fatalf("create parent order: %v", err)
	}

	// Snapshot the parent's original fields before any payment.
	originalParent, err := data.GetOrderInfoByTradeId(parentResp.TradeId)
	if err != nil {
		t.Fatalf("load original parent: %v", err)
	}

	subResp, err := SwitchNetwork(&request.SwitchNetworkRequest{
		TradeId: parentResp.TradeId,
		Token:   "usdt",
		Network: mdb.NetworkEthereum,
	})
	if err != nil {
		t.Fatalf("switch network create sub-order: %v", err)
	}

	// Load the sub-order to get its DB primary-key ID.
	subOrder, err := data.GetOrderInfoByTradeId(subResp.TradeId)
	if err != nil {
		t.Fatalf("load sub-order: %v", err)
	}

	err = OrderProcessing(&request.OrderProcessingRequest{
		ReceiveAddress:     subResp.ReceiveAddress,
		Token:              strings.ToUpper(subResp.Token),
		Network:            strings.ToLower(subResp.Network),
		TradeId:            subResp.TradeId,
		Amount:             subResp.ActualAmount,
		BlockTransactionId: "block_sub_paid",
	})
	if err != nil {
		t.Fatalf("order processing sub-order: %v", err)
	}

	// Sub-order must be paid with the block hash and no pending callback.
	sub, err := data.GetOrderInfoByTradeId(subResp.TradeId)
	if err != nil {
		t.Fatalf("reload sub-order: %v", err)
	}
	if sub.Status != mdb.StatusPaySuccess {
		t.Fatalf("sub-order status = %d, want %d", sub.Status, mdb.StatusPaySuccess)
	}
	if sub.BlockTransactionId != "block_sub_paid" {
		t.Fatalf("sub-order block_transaction_id = %q, want %q", sub.BlockTransactionId, "block_sub_paid")
	}
	if sub.CallBackConfirm != mdb.CallBackConfirmOk {
		t.Fatalf("sub-order callback_confirm = %d, want %d (no callback for sub-order)", sub.CallBackConfirm, mdb.CallBackConfirmOk)
	}

	// Parent must be paid but its own fields must be unchanged.
	parent, err := data.GetOrderInfoByTradeId(parentResp.TradeId)
	if err != nil {
		t.Fatalf("reload parent order: %v", err)
	}
	if parent.Status != mdb.StatusPaySuccess {
		t.Fatalf("parent status = %d, want %d", parent.Status, mdb.StatusPaySuccess)
	}
	if parent.BlockTransactionId != "" {
		t.Fatalf("parent block_transaction_id = %q, want empty (parent was not directly paid)", parent.BlockTransactionId)
	}
	if parent.ReceiveAddress != originalParent.ReceiveAddress {
		t.Fatalf("parent receive_address changed: got %q, want %q", parent.ReceiveAddress, originalParent.ReceiveAddress)
	}
	if parent.ActualAmount != originalParent.ActualAmount {
		t.Fatalf("parent actual_amount changed: got %v, want %v", parent.ActualAmount, originalParent.ActualAmount)
	}
	if parent.PayBySubId != subOrder.ID {
		t.Fatalf("parent pay_by_sub_id = %d, want %d (sub-order ID)", parent.PayBySubId, subOrder.ID)
	}
	if parent.CallBackConfirm != mdb.CallBackConfirmNo {
		t.Fatalf("parent callback_confirm = %d, want %d (callback must be queued)", parent.CallBackConfirm, mdb.CallBackConfirmNo)
	}
}

func TestOrderProcessingParentDirectPayExpiresOkPayProviderOrder(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add tron wallet: %v", err)
	}

	parentReq := newCreateTransactionRequest("order_parent_direct_okpay_expire", 1)
	parentReq.Network = mdb.NetworkTron
	parentResp, err := CreateTransaction(parentReq, nil)
	if err != nil {
		t.Fatalf("create parent order: %v", err)
	}

	subOrder := &mdb.Orders{
		TradeId:         "okpay_sub_parent_direct_expire",
		OrderId:         "okpay_sub_parent_direct_expire",
		ParentTradeId:   parentResp.TradeId,
		Amount:          parentResp.Amount,
		Currency:        parentResp.Currency,
		ActualAmount:    0.15,
		ReceiveAddress:  "OKPAY",
		Token:           "USDT",
		Network:         mdb.NetworkTron,
		Status:          mdb.StatusWaitPay,
		NotifyUrl:       "",
		CallBackConfirm: mdb.CallBackConfirmOk,
		PayProvider:     mdb.PaymentProviderOkPay,
	}
	if err := dao.Mdb.Create(subOrder).Error; err != nil {
		t.Fatalf("create okpay sub-order: %v", err)
	}
	providerRow := &mdb.ProviderOrder{
		TradeId:         subOrder.TradeId,
		Provider:        mdb.PaymentProviderOkPay,
		ProviderOrderID: "okp-parent-direct-expire",
		PayURL:          "https://t.me/ExampleWalletBot?start=shop_deposit--okpay-order-parent-direct-expire",
		Amount:          subOrder.ActualAmount,
		Coin:            subOrder.Token,
		Status:          mdb.ProviderOrderStatusPending,
	}
	if err := dao.Mdb.Create(providerRow).Error; err != nil {
		t.Fatalf("create provider row: %v", err)
	}

	err = OrderProcessing(&request.OrderProcessingRequest{
		ReceiveAddress:     parentResp.ReceiveAddress,
		Token:              strings.ToUpper(parentResp.Token),
		Network:            mdb.NetworkTron,
		TradeId:            parentResp.TradeId,
		Amount:             parentResp.ActualAmount,
		BlockTransactionId: "block_parent_direct_okpay_expire",
	})
	if err != nil {
		t.Fatalf("order processing parent direct pay: %v", err)
	}

	expiredSub, err := data.GetOrderInfoByTradeId(subOrder.TradeId)
	if err != nil {
		t.Fatalf("reload sub-order: %v", err)
	}
	if expiredSub.Status != mdb.StatusExpired {
		t.Fatalf("sub-order status = %d, want %d", expiredSub.Status, mdb.StatusExpired)
	}

	expiredProviderRow, err := data.GetProviderOrderByTradeIDAndProvider(subOrder.TradeId, mdb.PaymentProviderOkPay)
	if err != nil {
		t.Fatalf("reload provider row: %v", err)
	}
	if expiredProviderRow.Status != mdb.ProviderOrderStatusExpired {
		t.Fatalf("provider row status = %q, want %q", expiredProviderRow.Status, mdb.ProviderOrderStatusExpired)
	}
}

// TestOrderProcessingSubOrderExpiresSiblingsAndReleasesLocks verifies that when one
// sub-order is paid all sibling sub-orders are expired and their runtime locks (as
// well as the parent's lock) are released.
func TestOrderProcessingSubOrderExpiresSiblingsAndReleasesLocks(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add tron wallet: %v", err)
	}
	if _, err := data.AddWalletAddressWithNetwork(mdb.NetworkEthereum, "0xA1B2c3D4e5F60718293aBcDeF001122334455667"); err != nil {
		t.Fatalf("add ethereum wallet: %v", err)
	}
	if _, err := data.AddWalletAddressWithNetwork(mdb.NetworkBsc, "0xBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"); err != nil {
		t.Fatalf("add bsc wallet: %v", err)
	}

	parentReq := newCreateTransactionRequest("order_sib_expiry_test", 1)
	parentReq.Network = mdb.NetworkTron
	parentResp, err := CreateTransaction(parentReq, nil)
	if err != nil {
		t.Fatalf("create parent order: %v", err)
	}

	subEthResp, err := SwitchNetwork(&request.SwitchNetworkRequest{
		TradeId: parentResp.TradeId,
		Token:   "usdt",
		Network: mdb.NetworkEthereum,
	})
	if err != nil {
		t.Fatalf("switch to ethereum sub-order: %v", err)
	}

	bscTradeID := GenerateCode()
	bscAddress := strings.ToLower("0xBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB")
	subBsc := &mdb.Orders{
		TradeId:         bscTradeID,
		OrderId:         bscTradeID,
		ParentTradeId:   parentResp.TradeId,
		Amount:          parentResp.Amount,
		Currency:        parentResp.Currency,
		ActualAmount:    subEthResp.ActualAmount,
		ReceiveAddress:  bscAddress,
		Token:           "USDT",
		Network:         mdb.NetworkBsc,
		Status:          mdb.StatusWaitPay,
		IsSelected:      true,
		CallBackConfirm: mdb.CallBackConfirmOk,
		PaymentType:     mdb.PaymentTypeGmpay,
		PayProvider:     mdb.PaymentProviderOnChain,
	}
	if err := dao.Mdb.Create(subBsc).Error; err != nil {
		t.Fatalf("seed bsc sibling sub-order: %v", err)
	}
	if err := data.LockTransaction(mdb.NetworkBsc, bscAddress, "USDT", bscTradeID, subBsc.ActualAmount, time.Hour); err != nil {
		t.Fatalf("lock bsc sibling amount: %v", err)
	}

	// Pay the Ethereum sub-order.
	err = OrderProcessing(&request.OrderProcessingRequest{
		ReceiveAddress:     subEthResp.ReceiveAddress,
		Token:              strings.ToUpper(subEthResp.Token),
		Network:            strings.ToLower(subEthResp.Network),
		TradeId:            subEthResp.TradeId,
		Amount:             subEthResp.ActualAmount,
		BlockTransactionId: "block_sib_eth",
	})
	if err != nil {
		t.Fatalf("order processing eth sub-order: %v", err)
	}

	// BSC sibling must be expired.
	reloadedBsc, err := data.GetOrderInfoByTradeId(subBsc.TradeId)
	if err != nil {
		t.Fatalf("reload bsc sub-order: %v", err)
	}
	if reloadedBsc.Status != mdb.StatusExpired {
		t.Fatalf("bsc sibling status = %d, want %d (expired)", reloadedBsc.Status, mdb.StatusExpired)
	}

	// Parent runtime lock must be released.
	parentLock, err := data.GetTradeIdByWalletAddressAndAmountAndToken(
		mdb.NetworkTron, parentResp.ReceiveAddress, parentResp.Token, parentResp.ActualAmount)
	if err != nil {
		t.Fatalf("check parent runtime lock: %v", err)
	}
	if parentLock != "" {
		t.Fatalf("parent runtime lock still held: trade_id=%s", parentLock)
	}

	// BSC sibling runtime lock must be released.
	sibLock, err := data.GetTradeIdByWalletAddressAndAmountAndToken(
		mdb.NetworkBsc, subBsc.ReceiveAddress, subBsc.Token, subBsc.ActualAmount)
	if err != nil {
		t.Fatalf("check bsc sibling runtime lock: %v", err)
	}
	if sibLock != "" {
		t.Fatalf("bsc sibling runtime lock still held: trade_id=%s", sibLock)
	}

	// Ethereum sub-order runtime lock must also be released.
	ethLock, err := data.GetTradeIdByWalletAddressAndAmountAndToken(
		mdb.NetworkEthereum, subEthResp.ReceiveAddress, subEthResp.Token, subEthResp.ActualAmount)
	if err != nil {
		t.Fatalf("check eth sub-order runtime lock: %v", err)
	}
	if ethLock != "" {
		t.Fatalf("eth sub-order runtime lock still held: trade_id=%s", ethLock)
	}
}

func queueTestTonCredit(t *testing.T, tr *TonObservedTransfer) {
	t.Helper()
	addr, err := scanner.Canonical("ton", tr.ReceiveAddress)
	if err != nil {
		t.Fatal(err)
	}
	e := scanner.Activity{Network: "ton", TxID: tr.TxHashHex, TimeMS: tr.BlockTimeMs, Addresses: []string{addr}}
	if err := observeCredit(e, addr, tr.Token, tr.RawAmount, tr.BlockID); err != nil {
		t.Fatal(err)
	}
}

func TestCreateTransactionIdempotentReplayReturnsOriginalOrder(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	apiKey := &mdb.ApiKey{Pid: "1000", SecretKey: "test-key"}
	apiKey.ID = 41
	req := newCreateTransactionRequest("idempotent-placeholder", 12.34)
	req.Token = ""
	req.Network = ""
	req.RedirectUrl = "https://example.com/return"
	req.Name = "Same order"

	first, err := CreateTransaction(req, apiKey)
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	viper.Set("order_expiration_time", 60)
	second, err := CreateTransaction(req, apiKey)
	if err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}
	if second.TradeId != first.TradeId || second.OrderId != first.OrderId {
		t.Fatalf("replay returned a different order: first=%+v second=%+v", first, second)
	}
	if second.ExpirationTime != first.ExpirationTime {
		t.Fatalf("replay extended expiration: first=%d second=%d", first.ExpirationTime, second.ExpirationTime)
	}
	var count int64
	if err := dao.Mdb.Model(&mdb.Orders{}).Where("order_id = ?", req.OrderId).Count(&count).Error; err != nil {
		t.Fatalf("count orders: %v", err)
	}
	if count != 1 {
		t.Fatalf("order count = %d, want 1", count)
	}
}

func TestCreateTransactionIdempotentReplayRejectsChangedRequest(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	apiKey := &mdb.ApiKey{Pid: "1000", SecretKey: "test-key"}
	apiKey.ID = 42
	req := newCreateTransactionRequest("idempotent-conflict", 12.34)
	req.Token = ""
	req.Network = ""
	if _, err := CreateTransaction(req, apiKey); err != nil {
		t.Fatalf("first create: %v", err)
	}

	changed := *req
	changed.Amount = 12.35
	if _, err := CreateTransaction(&changed, apiKey); err != constant.OrderAlreadyExists {
		t.Fatalf("changed amount error = %v, want %v", err, constant.OrderAlreadyExists)
	}
	changed = *req
	changed.NotifyUrl = "https://93.184.216.35/other-callback"
	if _, err := CreateTransaction(&changed, apiKey); err != constant.OrderAlreadyExists {
		t.Fatalf("changed callback error = %v, want %v", err, constant.OrderAlreadyExists)
	}
}

func TestCreateTransactionIdempotentReplayRejectsOtherMerchant(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	owner := &mdb.ApiKey{Pid: "1000", SecretKey: "test-key"}
	owner.ID = 43
	other := &mdb.ApiKey{}
	other.ID = 44
	req := newCreateTransactionRequest("idempotent-owner", 12.34)
	req.Token = ""
	req.Network = ""
	if _, err := CreateTransaction(req, owner); err != nil {
		t.Fatalf("first create: %v", err)
	}
	if _, err := CreateTransaction(req, other); err != constant.OrderAlreadyExists {
		t.Fatalf("other merchant error = %v, want %v", err, constant.OrderAlreadyExists)
	}
}

func TestCreateTransactionConcurrentReplayCreatesOneOrder(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	apiKey := &mdb.ApiKey{Pid: "1000", SecretKey: "test-key"}
	apiKey.ID = 45
	const workers = 8
	responses := make(chan string, workers)
	errors := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := newCreateTransactionRequest("idempotent-concurrent", 12.34)
			req.Token = ""
			req.Network = ""
			resp, err := CreateTransaction(req, apiKey)
			if err != nil {
				errors <- err
				return
			}
			responses <- resp.TradeId
		}()
	}
	wg.Wait()
	close(errors)
	close(responses)
	for err := range errors {
		t.Fatalf("concurrent create: %v", err)
	}
	var tradeID string
	for got := range responses {
		if tradeID == "" {
			tradeID = got
		}
		if got != tradeID {
			t.Fatalf("concurrent replay returned trade_id %q, want %q", got, tradeID)
		}
	}
	var count int64
	if err := dao.Mdb.Model(&mdb.Orders{}).Where("order_id = ?", "idempotent-concurrent").Count(&count).Error; err != nil {
		t.Fatalf("count orders: %v", err)
	}
	if count != 1 {
		t.Fatalf("order count = %d, want 1", count)
	}
}

func TestGMPayReplayPreservesConflictForLegacyRowsAndEPay(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()
	owner := &mdb.ApiKey{BaseModel: mdb.BaseModel{ID: 1}, Pid: "1000", SecretKey: "test-key"}
	request := newCreateTransactionRequest("legacy", 12.34)
	request.Token, request.Network = "", ""
	legacy := &mdb.Orders{TradeId: "old-trade", OrderId: request.OrderId, ApiKeyID: owner.ID,
		Amount: request.Amount, Currency: request.Currency, NotifyUrl: request.NotifyUrl, PaymentType: mdb.PaymentTypeGmpay}
	if err := dao.Mdb.Create(legacy).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := CreateTransaction(request, owner); err != constant.OrderAlreadyExists {
		t.Fatalf("legacy retry: got %v", err)
	}
	request.OrderId, request.PaymentType = "epay-compat", mdb.PaymentTypeEpay
	if _, err := CreateTransaction(request, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateTransaction(request, owner); err != constant.OrderAlreadyExists {
		t.Fatalf("EPay retry: got %v", err)
	}
}

func TestGMPayReplayAfterConcurrentOrderInsertReleasesOnlyLosingReservation(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()
	owner := &mdb.ApiKey{BaseModel: mdb.BaseModel{ID: 1}, Pid: "1000", SecretKey: "test-key"}
	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatal(err)
	}
	request := newCreateTransactionRequest("competing-checkouts", 12.34)
	// Let the same merchant's first create win after this caller has already
	// read an empty result, forcing the database uniqueness conflict.
	var winner *mdb.Orders
	if err := dao.Mdb.Callback().Query().After("gorm:query").Register("test:other_gateway", func(tx *gorm.DB) {
		order, ok := tx.Statement.Dest.(*mdb.Orders)
		if !ok || order.ID != 0 || winner != nil {
			return
		}
		winner = &mdb.Orders{TradeId: "winning-trade", OrderId: request.OrderId, ApiKeyID: owner.ID,
			Amount: 12.34, Currency: "CNY", Token: "USDT", Network: "tron",
			PayProvider: mdb.PaymentProviderOnChain, PaymentType: mdb.PaymentTypeGmpay, NotifyUrl: request.NotifyUrl,
			ReceiveAddress: testutil.TronAddress, ActualAmount: 12.34, Status: mdb.StatusWaitPay}
		winner.CreateRequestHash = gmpayCreateRequestHash(winner, request.Amount)
		if err := data.LockTransaction(winner.Network, winner.ReceiveAddress, winner.Token, winner.TradeId, winner.ActualAmount, time.Hour); err != nil {
			t.Fatal(err)
		}
		if err := insertMerchantOrder(dao.Mdb, winner, owner); err != nil {
			t.Fatal(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	replay, err := CreateTransaction(request, owner)
	if err != nil || winner == nil || replay.TradeId != winner.TradeId || replay.ReceiveAddress != winner.ReceiveAddress || replay.ActualAmount != winner.ActualAmount {
		t.Fatalf("competing create returned %+v, %v", replay, err)
	}
	var locks []mdb.TransactionLock
	if err := dao.RuntimeDB.Find(&locks).Error; err != nil || len(locks) != 1 || locks[0].TradeId != winner.TradeId {
		t.Fatalf("reservations after concurrent insert: %+v, %v", locks, err)
	}
}

func TestWalletRemovedDuringNewAddressAssignment(t *testing.T) {
	for _, path := range []string{"create", "first-choice", "sub-order"} {
		t.Run(path, func(t *testing.T) {
			defer testutil.SetupTestDatabases(t)()
			wallet, err := data.AddWalletAddress(testutil.TronAddress)
			if err != nil {
				t.Fatal(err)
			}
			var parent mdb.Orders
			if path != "create" {
				parent = mdb.Orders{TradeId: "parent", OrderId: "merchant", Currency: "CNY", Amount: 1, Status: mdb.StatusWaitSelect}
				if path == "sub-order" {
					parent.Status = mdb.StatusWaitPay
					parent.Token, parent.Network, parent.PayProvider = "USDT", mdb.PaymentProviderOkPay, mdb.PaymentProviderOkPay
				}
				if err := dao.Mdb.Create(&parent).Error; err != nil {
					t.Fatal(err)
				}
			}

			previous := AcquirePaymentWatch
			t.Cleanup(func() { AcquirePaymentWatch = previous })
			// Interleave the wallet change after selection, exactly when the
			// scanner acknowledges the watch and before the order is persisted.
			AcquirePaymentWatch = func(string, string) (func(), error) {
				if path == "sub-order" {
					return nil, data.DeleteWalletAddressById(wallet.ID)
				}
				return nil, data.ChangeWalletAddressStatus(wallet.ID, mdb.TokenStatusDisable)
			}
			if path == "create" {
				_, err = CreateTransaction(newCreateTransactionRequest("merchant", 1), nil)
			} else {
				_, err = SwitchNetwork(&request.SwitchNetworkRequest{TradeId: parent.TradeId, Token: "USDT", Network: mdb.NetworkTron})
			}
			if !errors.Is(err, constant.NotAvailableWalletAddress) {
				t.Fatalf("stale allocation error = %v", err)
			}

			var locks int64
			if err := dao.RuntimeDB.Model(&mdb.TransactionLock{}).Count(&locks).Error; err != nil || locks != 0 {
				t.Fatalf("reservation after rollback: %d, %v", locks, err)
			}
			var stored []mdb.Orders
			if err := dao.Mdb.Find(&stored).Error; err != nil {
				t.Fatal(err)
			}
			if path == "create" && len(stored) != 0 || path != "create" && (len(stored) != 1 || stored[0].Status != parent.Status || stored[0].ReceiveAddress != "" || stored[0].IsSelected) {
				t.Fatalf("unexpected orders after rollback: %+v", stored)
			}
		})
	}
}

func TestSwitchNetworkDoesNotReuseHostedChildForOnChainTarget(t *testing.T) {
	defer testutil.SetupTestDatabases(t)()

	parent := &mdb.Orders{
		TradeId:        "switch-provider-boundary-parent",
		OrderId:        "switch-provider-boundary-parent",
		Amount:         100,
		Currency:       "CNY",
		ActualAmount:   100,
		ReceiveAddress: "0x1111111111111111111111111111111111111111",
		Token:          "USDT",
		Network:        mdb.NetworkEthereum,
		Status:         mdb.StatusWaitPay,
		PayProvider:    mdb.PaymentProviderOnChain,
	}
	if err := dao.Mdb.Create(parent).Error; err != nil {
		t.Fatal(err)
	}
	hosted := &mdb.Orders{
		TradeId:        "switch-provider-boundary-hosted",
		OrderId:        "switch-provider-boundary-hosted",
		ParentTradeId:  parent.TradeId,
		Amount:         parent.Amount,
		Currency:       parent.Currency,
		ActualAmount:   0.15,
		ReceiveAddress: "OKPAY",
		Token:          "USDT",
		Network:        mdb.NetworkTron,
		Status:         mdb.StatusWaitPay,
		PayProvider:    mdb.PaymentProviderOkPay,
	}
	if err := dao.Mdb.Create(hosted).Error; err != nil {
		t.Fatal(err)
	}

	resp, err := SwitchNetwork(&request.SwitchNetworkRequest{TradeId: parent.TradeId, Token: "USDT", Network: mdb.NetworkTron})
	if !errors.Is(err, constant.SubOrderLimitExceeded) {
		t.Fatalf("switch returned response=%+v err=%v, want provider-aware sub-order limit", resp, err)
	}
}

func TestSwitchNetworkRepeatedAndAlternatingCallsDoNotRenewExpirationOrLocks(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"usdt":0.1}}`, "json"); err != nil {
		t.Fatalf("set forced rate: %v", err)
	}
	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatalf("add tron wallet: %v", err)
	}
	if _, err := data.AddWalletAddressWithNetwork(mdb.NetworkEthereum, "0x1111111111111111111111111111111111111111"); err != nil {
		t.Fatalf("add eth wallet: %v", err)
	}

	parentResp, err := CreateTransaction(newCreateTransactionRequest("adv11-repeat-parent", 10), nil)
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}

	// Anchor parent 5 minutes in the past with 5 minutes left on its lock.
	origCreatedAt := time.Now().UTC().Truncate(time.Second).Add(-5 * time.Minute)
	origDeadline := origCreatedAt.Add(config.GetOrderExpirationTimeDuration())
	if err := dao.Mdb.Model(&mdb.Orders{}).Where("trade_id = ?", parentResp.TradeId).
		UpdateColumn("created_at", origCreatedAt).Error; err != nil {
		t.Fatalf("backdate parent: %v", err)
	}
	if err := dao.RuntimeDB.Model(&mdb.TransactionLock{}).Where("trade_id = ?", parentResp.TradeId).
		UpdateColumn("expires_at", origDeadline).Error; err != nil {
		t.Fatalf("backdate parent lock: %v", err)
	}

	// Create the unique sub-order; it must inherit parent's original payment window.
	subResp, err := SwitchNetwork(&request.SwitchNetworkRequest{
		TradeId: parentResp.TradeId,
		Token:   "USDT",
		Network: mdb.NetworkEthereum,
	})
	if err != nil {
		t.Fatalf("create ethereum sub-order: %v", err)
	}
	if subResp.TradeId == parentResp.TradeId {
		t.Fatalf("expected distinct child trade_id, got parent %q", subResp.TradeId)
	}
	expectedExpMs := origDeadline.UnixMilli()
	if subResp.ExpirationTime != expectedExpMs || subResp.CreatedAt != origCreatedAt.UnixMilli() {
		t.Fatalf("sub-order window = (created=%d, exp=%d), want (%d, %d)",
			subResp.CreatedAt, subResp.ExpirationTime, origCreatedAt.UnixMilli(), expectedExpMs)
	}

	var childLockBefore mdb.TransactionLock
	if err := dao.RuntimeDB.Where("trade_id = ?", subResp.TradeId).Take(&childLockBefore).Error; err != nil {
		t.Fatalf("load child lock: %v", err)
	}
	if childLockBefore.ExpiresAt.After(origDeadline.Add(time.Second)) {
		t.Fatalf("child lock expiry %v exceeded parent deadline %v", childLockBefore.ExpiresAt, origDeadline)
	}

	// Repeatedly alternate between child and parent; timestamps and locks must never move.
	targets := []struct {
		network     string
		wantTradeID string
		wantAddr    string
	}{
		{mdb.NetworkEthereum, subResp.TradeId, subResp.ReceiveAddress},
		{mdb.NetworkTron, parentResp.TradeId, parentResp.ReceiveAddress},
		{mdb.NetworkEthereum, subResp.TradeId, subResp.ReceiveAddress},
		{mdb.NetworkEthereum, subResp.TradeId, subResp.ReceiveAddress},
		{mdb.NetworkTron, parentResp.TradeId, parentResp.ReceiveAddress},
	}
	for i, tc := range targets {
		resp, err := SwitchNetwork(&request.SwitchNetworkRequest{
			TradeId: parentResp.TradeId,
			Token:   "USDT",
			Network: tc.network,
		})
		if err != nil {
			t.Fatalf("iteration %d (%s): %v", i, tc.network, err)
		}
		if resp.TradeId != tc.wantTradeID || resp.ReceiveAddress != tc.wantAddr || !resp.IsSelected {
			t.Fatalf("iteration %d (%s): got trade=%q addr=%q selected=%v", i, tc.network, resp.TradeId, resp.ReceiveAddress, resp.IsSelected)
		}
		if resp.ExpirationTime != expectedExpMs || resp.CreatedAt != origCreatedAt.UnixMilli() {
			t.Fatalf("iteration %d (%s): expiration/created_at drifted: got (%d, %d), want (%d, %d)",
				i, tc.network, resp.CreatedAt, resp.ExpirationTime, origCreatedAt.UnixMilli(), expectedExpMs)
		}

		parentRow, err := data.GetOrderInfoByTradeId(parentResp.TradeId)
		if err != nil {
			t.Fatalf("reload parent: %v", err)
		}
		childRow, err := data.GetOrderInfoByTradeId(subResp.TradeId)
		if err != nil {
			t.Fatalf("reload child: %v", err)
		}
		if !parentRow.CreatedAt.StdTime().Equal(origCreatedAt) || !childRow.CreatedAt.StdTime().Equal(origCreatedAt) {
			t.Fatalf("iteration %d: order created_at mutated: parent=%v child=%v want=%v",
				i, parentRow.CreatedAt.StdTime(), childRow.CreatedAt.StdTime(), origCreatedAt)
		}
		if parentRow.IsSelected != (tc.wantTradeID == parentResp.TradeId) || childRow.IsSelected != (tc.wantTradeID == subResp.TradeId) {
			t.Fatalf("iteration %d: unexpected is_selected: parent=%v child=%v", i, parentRow.IsSelected, childRow.IsSelected)
		}

		var parentLock, childLock mdb.TransactionLock
		if err := dao.RuntimeDB.Where("trade_id = ?", parentResp.TradeId).Take(&parentLock).Error; err != nil {
			t.Fatalf("reload parent lock: %v", err)
		}
		if err := dao.RuntimeDB.Where("trade_id = ?", subResp.TradeId).Take(&childLock).Error; err != nil {
			t.Fatalf("reload child lock: %v", err)
		}
		if !parentLock.ExpiresAt.Equal(origDeadline) {
			t.Fatalf("iteration %d: parent lock renewed from %v to %v", i, origDeadline, parentLock.ExpiresAt)
		}
		if !childLock.ExpiresAt.Equal(childLockBefore.ExpiresAt) {
			t.Fatalf("iteration %d: child lock renewed from %v to %v", i, childLockBefore.ExpiresAt, childLock.ExpiresAt)
		}
	}
}

func TestSwitchNetworkHostedReuseDoesNotRenewExpirationOrParentLock(t *testing.T) {
	t.Run("okpay", func(t *testing.T) {
		cleanup := testutil.SetupTestDatabases(t)
		defer cleanup()

		if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"usdt":0.1}}`, "json"); err != nil {
			t.Fatal(err)
		}
		if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
			t.Fatal(err)
		}
		if err := data.SetSetting(mdb.SettingGroupOkPay, mdb.SettingKeyOkPayEnabled, "true", mdb.SettingTypeBool); err != nil {
			t.Fatal(err)
		}
		if err := data.SetSetting(mdb.SettingGroupOkPay, mdb.SettingKeyOkPayShopID, "shop-adv11", mdb.SettingTypeString); err != nil {
			t.Fatal(err)
		}
		if err := data.SetSetting(mdb.SettingGroupOkPay, mdb.SettingKeyOkPayShopToken, "token-adv11", mdb.SettingTypeString); err != nil {
			t.Fatal(err)
		}
		if err := data.SetSetting(mdb.SettingGroupOkPay, mdb.SettingKeyOkPayCallbackURL, "https://example.com/okpay/notify", mdb.SettingTypeString); err != nil {
			t.Fatal(err)
		}

		origFactory := http_client.ClientFactory
		t.Cleanup(func() { http_client.ClientFactory = origFactory })
		createCalls := 0
		http_client.ClientFactory = func() *resty.Client {
			return resty.NewWithClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				createCalls++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"status":"success","code":200,"data":{"order_id":"okp-adv11","pay_url":"https://pay.okaypay.test/adv11"}}`)),
				}, nil
			})})
		}

		parentResp, err := CreateTransaction(newCreateTransactionRequest("adv11-okpay-parent", 10), nil)
		if err != nil {
			t.Fatal(err)
		}
		origCreatedAt := time.Now().UTC().Truncate(time.Second).Add(-6 * time.Minute)
		origDeadline := origCreatedAt.Add(config.GetOrderExpirationTimeDuration())
		if err := dao.Mdb.Model(&mdb.Orders{}).Where("trade_id = ?", parentResp.TradeId).
			UpdateColumn("created_at", origCreatedAt).Error; err != nil {
			t.Fatal(err)
		}
		if err := dao.RuntimeDB.Model(&mdb.TransactionLock{}).Where("trade_id = ?", parentResp.TradeId).
			UpdateColumn("expires_at", origDeadline).Error; err != nil {
			t.Fatal(err)
		}

		first, err := SwitchNetwork(&request.SwitchNetworkRequest{TradeId: parentResp.TradeId, Token: "USDT", Network: mdb.PaymentProviderOkPay})
		if err != nil {
			t.Fatalf("switch to okpay: %v", err)
		}
		if first.ExpirationTime != origDeadline.UnixMilli() || first.PaymentUrl != "https://pay.okaypay.test/adv11" {
			t.Fatalf("first okpay response = %+v, want exp=%d", first, origDeadline.UnixMilli())
		}

		for i := 0; i < 3; i++ {
			reused, err := SwitchNetwork(&request.SwitchNetworkRequest{TradeId: parentResp.TradeId, Token: "USDT", Network: mdb.PaymentProviderOkPay})
			if err != nil {
				t.Fatalf("okpay reuse %d: %v", i, err)
			}
			if reused.TradeId != first.TradeId || reused.ExpirationTime != origDeadline.UnixMilli() || reused.PaymentUrl != first.PaymentUrl {
				t.Fatalf("okpay reuse %d drifted: %+v", i, reused)
			}
		}
		if createCalls != 1 {
			t.Fatalf("okpay create calls = %d, want 1", createCalls)
		}

		parentRow, err := data.GetOrderInfoByTradeId(parentResp.TradeId)
		if err != nil || !parentRow.CreatedAt.StdTime().Equal(origCreatedAt) {
			t.Fatalf("parent created_at drifted: row=%+v err=%v", parentRow, err)
		}
		childRow, err := data.GetOrderInfoByTradeId(first.TradeId)
		if err != nil || !childRow.CreatedAt.StdTime().Equal(origCreatedAt) {
			t.Fatalf("okpay child created_at drifted: row=%+v err=%v", childRow, err)
		}
		var parentLock mdb.TransactionLock
		if err := dao.RuntimeDB.Where("trade_id = ?", parentResp.TradeId).Take(&parentLock).Error; err != nil {
			t.Fatal(err)
		}
		if !parentLock.ExpiresAt.Equal(origDeadline) {
			t.Fatalf("parent lock renewed by okpay switch: got %v, want %v", parentLock.ExpiresAt, origDeadline)
		}
	})

	t.Run("xlayer", func(t *testing.T) {
		cleanup := testutil.SetupTestDatabases(t)
		defer cleanup()

		seedXLayerSettings(t, "")
		seedXLayerRate(t)
		if err := data.SetSetting(mdb.SettingGroupXLayer, mdb.SettingKeyXLayerEnabled, "true", mdb.SettingTypeBool); err != nil {
			t.Fatal(err)
		}
		if err := data.SetSetting(mdb.SettingGroupXLayer, mdb.SettingKeyXLayerAllowTokens, "USDT0,USDC", mdb.SettingTypeString); err != nil {
			t.Fatal(err)
		}
		if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
			t.Fatal(err)
		}

		origFactory := http_client.ClientFactory
		t.Cleanup(func() { http_client.ClientFactory = origFactory })
		var gotExpireSeconds int
		createCalls := 0
		http_client.ClientFactory = func() *resty.Client {
			return resty.NewWithClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				createCalls++
				bodyBytes, _ := io.ReadAll(req.Body)
				// Extract expireSeconds from JSON payload via simple check
				var payload struct {
					ExpireSeconds int `json:"expireSeconds"`
				}
				_ = json.Unmarshal(bodyBytes, &payload)
				gotExpireSeconds = payload.ExpireSeconds
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"code":0,"data":{"paymentIntentId":"pi-adv11","checkoutUrl":"https://web3.okx.com/pay/checkout/adv11"}}`)),
				}, nil
			})})
		}

		parentResp, err := CreateTransaction(newCreateTransactionRequest("adv11-xlayer-parent", 10), nil)
		if err != nil {
			t.Fatal(err)
		}
		origCreatedAt := time.Now().UTC().Truncate(time.Second).Add(-7 * time.Minute)
		origDeadline := origCreatedAt.Add(config.GetOrderExpirationTimeDuration())
		if err := dao.Mdb.Model(&mdb.Orders{}).Where("trade_id = ?", parentResp.TradeId).
			UpdateColumn("created_at", origCreatedAt).Error; err != nil {
			t.Fatal(err)
		}
		if err := dao.RuntimeDB.Model(&mdb.TransactionLock{}).Where("trade_id = ?", parentResp.TradeId).
			UpdateColumn("expires_at", origDeadline).Error; err != nil {
			t.Fatal(err)
		}

		first, err := SwitchNetwork(&request.SwitchNetworkRequest{TradeId: parentResp.TradeId, Token: "USDT0", Network: mdb.PaymentProviderXLayer})
		if err != nil {
			t.Fatalf("switch to xlayer: %v", err)
		}
		if first.ExpirationTime != origDeadline.UnixMilli() {
			t.Fatalf("first xlayer expiration = %d, want %d", first.ExpirationTime, origDeadline.UnixMilli())
		}
		if gotExpireSeconds <= 0 || gotExpireSeconds > 200 {
			t.Fatalf("xlayer expireSeconds = %d, want bounded to ~180s remaining window", gotExpireSeconds)
		}

		for i := 0; i < 3; i++ {
			reused, err := SwitchNetwork(&request.SwitchNetworkRequest{TradeId: parentResp.TradeId, Token: "USDT0", Network: mdb.PaymentProviderXLayer})
			if err != nil {
				t.Fatalf("xlayer reuse %d: %v", i, err)
			}
			if reused.TradeId != first.TradeId || reused.ExpirationTime != origDeadline.UnixMilli() {
				t.Fatalf("xlayer reuse %d drifted: %+v", i, reused)
			}
		}
		if createCalls != 1 {
			t.Fatalf("xlayer create calls = %d, want 1", createCalls)
		}

		parentRow, err := data.GetOrderInfoByTradeId(parentResp.TradeId)
		if err != nil || !parentRow.CreatedAt.StdTime().Equal(origCreatedAt) {
			t.Fatalf("parent created_at drifted: row=%+v err=%v", parentRow, err)
		}
		var parentLock mdb.TransactionLock
		if err := dao.RuntimeDB.Where("trade_id = ?", parentResp.TradeId).Take(&parentLock).Error; err != nil {
			t.Fatal(err)
		}
		if !parentLock.ExpiresAt.Equal(origDeadline) {
			t.Fatalf("parent lock renewed by xlayer switch: got %v, want %v", parentLock.ExpiresAt, origDeadline)
		}
	})
}

func TestSwitchNetworkWaitSelectPlaceholderPreservesWindowAndRejectsExpired(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"usdt":0.1}}`, "json"); err != nil {
		t.Fatal(err)
	}
	if _, err := data.AddWalletAddress(testutil.TronAddress); err != nil {
		t.Fatal(err)
	}

	req := newCreateTransactionRequest("adv11-placeholder-window", 10)
	req.Token = ""
	req.Network = ""
	placeholder, err := CreateTransaction(req, nil)
	if err != nil {
		t.Fatalf("create placeholder: %v", err)
	}

	origCreatedAt := time.Now().UTC().Truncate(time.Second).Add(-6 * time.Minute)
	origDeadline := origCreatedAt.Add(config.GetOrderExpirationTimeDuration())
	if err := dao.Mdb.Model(&mdb.Orders{}).Where("trade_id = ?", placeholder.TradeId).
		UpdateColumn("created_at", origCreatedAt).Error; err != nil {
		t.Fatal(err)
	}

	completed, err := SwitchNetwork(&request.SwitchNetworkRequest{
		TradeId: placeholder.TradeId,
		Token:   "USDT",
		Network: mdb.NetworkTron,
	})
	if err != nil {
		t.Fatalf("complete placeholder: %v", err)
	}
	if completed.TradeId != placeholder.TradeId || completed.Status != mdb.StatusWaitPay {
		t.Fatalf("unexpected completion response: %+v", completed)
	}
	if completed.CreatedAt != origCreatedAt.UnixMilli() || completed.ExpirationTime != origDeadline.UnixMilli() {
		t.Fatalf("placeholder completion extended window: got (created=%d, exp=%d), want (%d, %d)",
			completed.CreatedAt, completed.ExpirationTime, origCreatedAt.UnixMilli(), origDeadline.UnixMilli())
	}

	var lockAfterComplete mdb.TransactionLock
	if err := dao.RuntimeDB.Where("trade_id = ?", placeholder.TradeId).Take(&lockAfterComplete).Error; err != nil {
		t.Fatalf("load placeholder lock: %v", err)
	}
	if lockAfterComplete.ExpiresAt.After(origDeadline.Add(time.Second)) {
		t.Fatalf("placeholder lock %v exceeded original deadline %v", lockAfterComplete.ExpiresAt, origDeadline)
	}

	// Repeating SwitchNetwork after completion must not extend expiration or lock.
	for i := 0; i < 3; i++ {
		again, err := SwitchNetwork(&request.SwitchNetworkRequest{
			TradeId: placeholder.TradeId,
			Token:   "USDT",
			Network: mdb.NetworkTron,
		})
		if err != nil {
			t.Fatalf("repeat switch %d: %v", i, err)
		}
		if again.ExpirationTime != origDeadline.UnixMilli() || again.CreatedAt != origCreatedAt.UnixMilli() {
			t.Fatalf("repeat switch %d drifted window: %+v", i, again)
		}
	}
	var lockAfterRepeat mdb.TransactionLock
	if err := dao.RuntimeDB.Where("trade_id = ?", placeholder.TradeId).Take(&lockAfterRepeat).Error; err != nil {
		t.Fatal(err)
	}
	if !lockAfterRepeat.ExpiresAt.Equal(lockAfterComplete.ExpiresAt) {
		t.Fatalf("repeat switch changed lock expiry from %v to %v", lockAfterComplete.ExpiresAt, lockAfterRepeat.ExpiresAt)
	}

	// An already-timed-out status=4 placeholder must not be revived even before processExpiredOrders runs.
	expiredReq := newCreateTransactionRequest("adv11-placeholder-expired", 10)
	expiredReq.Token = ""
	expiredReq.Network = ""
	expiredPlaceholder, err := CreateTransaction(expiredReq, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := dao.Mdb.Model(&mdb.Orders{}).Where("trade_id = ?", expiredPlaceholder.TradeId).
		UpdateColumn("created_at", time.Now().UTC().Add(-config.GetOrderExpirationTimeDuration()-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := SwitchNetwork(&request.SwitchNetworkRequest{
		TradeId: expiredPlaceholder.TradeId,
		Token:   "USDT",
		Network: mdb.NetworkTron,
	}); !errors.Is(err, constant.OrderNotWaitPay) {
		t.Fatalf("timed-out placeholder switch error = %v, want %v", err, constant.OrderNotWaitPay)
	}
	var expiredLocks int64
	if err := dao.RuntimeDB.Model(&mdb.TransactionLock{}).Where("trade_id = ?", expiredPlaceholder.TradeId).Count(&expiredLocks).Error; err != nil || expiredLocks != 0 {
		t.Fatalf("timed-out placeholder acquired lock: count=%d err=%v", expiredLocks, err)
	}
}

func TestSwitchNetworkWaitSelectHostedPlaceholderPreservesWindow(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()

	if err := data.SetSetting("rate", "rate.forced_rate_list", `{"cny":{"usdt":0.1,"usdc":0.1}}`, "json"); err != nil {
		t.Fatal(err)
	}
	if err := data.SetSetting(mdb.SettingGroupOkPay, mdb.SettingKeyOkPayEnabled, "true", mdb.SettingTypeBool); err != nil {
		t.Fatal(err)
	}
	if err := data.SetSetting(mdb.SettingGroupOkPay, mdb.SettingKeyOkPayShopID, "shop-ph-adv11", mdb.SettingTypeString); err != nil {
		t.Fatal(err)
	}
	if err := data.SetSetting(mdb.SettingGroupOkPay, mdb.SettingKeyOkPayShopToken, "token-ph-adv11", mdb.SettingTypeString); err != nil {
		t.Fatal(err)
	}
	if err := data.SetSetting(mdb.SettingGroupOkPay, mdb.SettingKeyOkPayCallbackURL, "https://example.com/okpay/notify", mdb.SettingTypeString); err != nil {
		t.Fatal(err)
	}
	seedXLayerSettings(t, "")
	if err := data.SetSetting(mdb.SettingGroupXLayer, mdb.SettingKeyXLayerEnabled, "true", mdb.SettingTypeBool); err != nil {
		t.Fatal(err)
	}
	if err := data.SetSetting(mdb.SettingGroupXLayer, mdb.SettingKeyXLayerAllowTokens, "USDT0", mdb.SettingTypeString); err != nil {
		t.Fatal(err)
	}

	origFactory := http_client.ClientFactory
	t.Cleanup(func() { http_client.ClientFactory = origFactory })
	http_client.ClientFactory = func() *resty.Client {
		return resty.NewWithClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Host, "okaypay") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"status":"success","code":200,"data":{"order_id":"okp-ph","pay_url":"https://pay.okaypay.test/ph"}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"code":0,"data":{"paymentIntentId":"pi-ph","checkoutUrl":"https://web3.okx.com/pay/checkout/ph"}}`)),
			}, nil
		})})
	}

	cases := []struct {
		name    string
		network string
		token   string
		wantURL string
	}{
		{name: "okpay", network: mdb.PaymentProviderOkPay, token: "USDT", wantURL: "https://pay.okaypay.test/ph"},
		{name: "xlayer", network: mdb.PaymentProviderXLayer, token: "USDT0", wantURL: "https://web3.okx.com/pay/checkout/ph"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := newCreateTransactionRequest("adv11-ph-"+tc.name, 10)
			req.Token = ""
			req.Network = ""
			ph, err := CreateTransaction(req, nil)
			if err != nil {
				t.Fatal(err)
			}
			origCreatedAt := time.Now().UTC().Truncate(time.Second).Add(-5 * time.Minute)
			origDeadline := origCreatedAt.Add(config.GetOrderExpirationTimeDuration())
			if err := dao.Mdb.Model(&mdb.Orders{}).Where("trade_id = ?", ph.TradeId).
				UpdateColumn("created_at", origCreatedAt).Error; err != nil {
				t.Fatal(err)
			}

			first, err := SwitchNetwork(&request.SwitchNetworkRequest{TradeId: ph.TradeId, Token: tc.token, Network: tc.network})
			if err != nil {
				t.Fatalf("complete %s placeholder: %v", tc.name, err)
			}
			if first.TradeId != ph.TradeId || first.PaymentUrl != tc.wantURL || first.ExpirationTime != origDeadline.UnixMilli() {
				t.Fatalf("first %s response = %+v, want exp=%d url=%q", tc.name, first, origDeadline.UnixMilli(), tc.wantURL)
			}
			for i := 0; i < 3; i++ {
				reused, err := SwitchNetwork(&request.SwitchNetworkRequest{TradeId: ph.TradeId, Token: tc.token, Network: tc.network})
				if err != nil {
					t.Fatalf("repeat %s switch %d: %v", tc.name, i, err)
				}
				if reused.TradeId != ph.TradeId || reused.ExpirationTime != origDeadline.UnixMilli() || reused.CreatedAt != origCreatedAt.UnixMilli() {
					t.Fatalf("repeat %s switch %d drifted: %+v", tc.name, i, reused)
				}
			}
			row, err := data.GetOrderInfoByTradeId(ph.TradeId)
			if err != nil || !row.CreatedAt.StdTime().Equal(origCreatedAt) {
				t.Fatalf("%s parent created_at drifted: row=%+v err=%v", tc.name, row, err)
			}
		})
	}
}
