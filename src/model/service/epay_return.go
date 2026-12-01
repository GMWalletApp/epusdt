package service

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/GMWalletApp/epusdt/config"
	"github.com/GMWalletApp/epusdt/model/dao"
	"github.com/GMWalletApp/epusdt/model/mdb"
	"github.com/GMWalletApp/epusdt/model/response"
	"github.com/GMWalletApp/epusdt/util/constant"
	"github.com/GMWalletApp/epusdt/util/sign"
)

type EPayReturnRedirect struct {
	TargetURL          string
	IsMerchantRedirect bool
}

func isEPayOrder(order *mdb.Orders) bool {
	return order != nil && strings.EqualFold(order.PaymentType, mdb.PaymentTypeEpay)
}

func buildCheckoutCounterPath(tradeID string) string {
	return "/pay/checkout-counter/" + tradeID
}

func buildAbsoluteAppURL(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	base := strings.TrimRight(strings.TrimSpace(config.GetAppUri()), "/")
	if base == "" {
		return path
	}
	return base + path
}

func buildEPayReturnPath(tradeID string) string {
	return "/pay/return/" + tradeID
}

// epayMerchantHome gives an unpaid buyer a destination outside the signed success flow.
func epayMerchantHome(order *mdb.Orders) string {
	if !isEPayOrder(order) {
		return ""
	}
	target, err := url.Parse(strings.TrimSpace(order.RedirectUrl))
	if err != nil || target.Hostname() == "" || target.User != nil || (target.Scheme != "https" && target.Scheme != "http") {
		return ""
	}
	return (&url.URL{Scheme: target.Scheme, Host: target.Host, Path: "/"}).String()
}

func buildPublicRedirectURL(order *mdb.Orders) string {
	if order == nil {
		return ""
	}
	raw := strings.TrimSpace(order.RedirectUrl)
	if raw == "" || !isEPayOrder(order) {
		return raw
	}
	return buildAbsoluteAppURL(buildEPayReturnPath(order.TradeId))
}

func ResolveOrderApiKey(order *mdb.Orders) (*mdb.ApiKey, error) {
	if order == nil || order.ApiKeyID == 0 || order.CallbackSigningKeyID == 0 {
		return nil, constant.OrderApiKeyUnavailableErr
	}
	var row mdb.CallbackSigningKey
	if err := dao.Mdb.Where("id = ? AND api_key_id = ?", order.CallbackSigningKeyID, order.ApiKeyID).Limit(1).Find(&row).Error; err != nil {
		return nil, err
	}
	if row.ID == 0 {
		return nil, constant.OrderApiKeyUnavailableErr
	}
	return &mdb.ApiKey{BaseModel: mdb.BaseModel{ID: row.ApiKeyID}, Pid: row.Pid, SecretKey: row.SecretKey}, nil
}

func epayResultType(order *mdb.Orders) string {
	if order == nil {
		return "alipay"
	}
	if epayType := strings.TrimSpace(order.EpayType); epayType != "" {
		return epayType
	}
	return "alipay"
}

func BuildEPayResultParams(order *mdb.Orders, apiKeyRow *mdb.ApiKey) (map[string]string, error) {
	if !isEPayOrder(order) || order.Status != mdb.StatusPaySuccess || apiKeyRow == nil || strings.TrimSpace(apiKeyRow.SecretKey) == "" {
		return nil, constant.EPayReturnSignatureErr
	}

	pidInt, err := strconv.Atoi(strings.TrimSpace(apiKeyRow.Pid))
	if err != nil {
		return nil, constant.EPayReturnSignatureErr
	}

	notifyData := response.OrderNotifyResponseEpay{
		PID:         pidInt,
		TradeNo:     order.TradeId,
		OutTradeNo:  order.OrderId,
		Type:        epayResultType(order),
		Name:        order.Name,
		Money:       fmt.Sprintf("%.4f", order.Amount),
		TradeStatus: "TRADE_SUCCESS",
	}

	signstr, err := sign.Get(notifyData, apiKeyRow.SecretKey)
	if err != nil {
		return nil, constant.EPayReturnSignatureErr
	}

	return map[string]string{
		"pid":          strconv.Itoa(pidInt),
		"trade_no":     notifyData.TradeNo,
		"out_trade_no": notifyData.OutTradeNo,
		"type":         notifyData.Type,
		"name":         notifyData.Name,
		"money":        notifyData.Money,
		"trade_status": notifyData.TradeStatus,
		"sign":         signstr,
		"sign_type":    "MD5",
	}, nil
}

func appendQueryParams(rawURL string, params map[string]string) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", constant.OrderRedirectURLErr
	}

	targetURL, err := url.Parse(rawURL)
	if err != nil {
		return "", constant.OrderRedirectURLErr
	}

	query := targetURL.Query()
	for key, value := range params {
		query.Set(key, value)
	}
	targetURL.RawQuery = query.Encode()
	return targetURL.String(), nil
}

func ResolveEPayReturnRedirect(tradeID string) (*EPayReturnRedirect, error) {
	order, err := GetOrderInfoByTradeId(tradeID)
	if err != nil {
		return nil, err
	}

	if !isEPayOrder(order) || order.Status != mdb.StatusPaySuccess {
		return &EPayReturnRedirect{
			TargetURL: buildCheckoutCounterPath(order.TradeId),
		}, nil
	}

	if order.ParentTradeId != "" {
		// The cashier follows the paid attempt. The merchant identifies the
		// sale by the parent order, which also signs its asynchronous notice.
		parent, err := GetOrderInfoByTradeId(order.ParentTradeId)
		if err != nil {
			return nil, err
		}
		if parent.ApiKeyID != order.ApiKeyID {
			return nil, constant.EPayReturnSignatureErr
		}
		order = parent
	}

	rawMerchantURL := strings.TrimSpace(order.RedirectUrl)
	if rawMerchantURL == "" {
		return nil, constant.OrderRedirectURLErr
	}

	apiKeyRow, err := ResolveOrderApiKey(order)
	if err != nil {
		return nil, err
	}

	params, err := BuildEPayResultParams(order, apiKeyRow)
	if err != nil {
		return nil, err
	}

	targetURL, err := appendQueryParams(rawMerchantURL, params)
	if err != nil {
		return nil, err
	}

	return &EPayReturnRedirect{
		TargetURL:          targetURL,
		IsMerchantRedirect: true,
	}, nil
}
