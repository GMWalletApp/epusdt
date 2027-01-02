package admin

import (
	"encoding/json"
	"fmt"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/GMWalletApp/epusdt/config"
	"github.com/GMWalletApp/epusdt/model/dao"
	"github.com/GMWalletApp/epusdt/model/data"
	"github.com/GMWalletApp/epusdt/model/mdb"
	"github.com/GMWalletApp/epusdt/telegram"
	"github.com/GMWalletApp/epusdt/util/constant"
	appLog "github.com/GMWalletApp/epusdt/util/log"
	"github.com/GMWalletApp/epusdt/util/security"
	"github.com/labstack/echo/v4"
)

// SettingUpsertItem is a single setting entry for batch upsert.
// Supported groups and keys:
//
//   - group=rate:
//     rate.forced_rate_list  (json)   — override rate map, e.g. {"cny":{"usdt":0.14635,"ton":0.5}}; base/coin keys are normalized to lowercase
//     rate.api_url           (string) — optional external rate API URL used by auto mode
//     rate.mode              (string) — fixed or auto (default fixed)
//     rate.cache_ttl_seconds (int)    — automatic cache TTL in seconds (10-86400, default 300)
//     rate.adjust_percent    (float)  — rate adjustment percentage
//     rate.okx_c2c_enabled   (bool)   — use OKX C2C rate feed
//
//   - group=epay:
//     epay.default_token     (string) — default token for EPAY submit.php, e.g. "usdt"; ignored when a supported type=token.network selector is supplied; empty allows status=4 placeholders when request token/network are also absent
//     epay.default_currency  (string) — default fiat currency for EPAY submit.php, e.g. "cny"; still applies when a supported type selector is supplied; empty falls back to cny
//     epay.default_network   (string) — default network for EPAY submit.php, e.g. "tron" or "ton"; ignored when a supported type=token.network selector is supplied; empty allows status=4 placeholders when request token/network are also absent
//
//   - group=okpay:
//     okpay.enabled          (bool)   — enable OkPay as a switch-network payment option
//     okpay.shop_id          (string) — OkPay merchant/shop identifier
//     okpay.shop_token       (string) — OkPay signing token
//     okpay.api_url          (string) — OkPay API base URL
//     okpay.callback_url     (string) — server callback URL used for OkPay notify
//     okpay.return_url       (string) — optional default browser return URL after payment
//     okpay.timeout_seconds  (int)    — outbound OkPay API timeout in seconds
//     okpay.allow_tokens     (string) — comma-separated allowed tokens, e.g. "USDT,TRX"
//
//   - group=xlayer:
//     xlayer.enabled         (bool)   — enable X Layer (OKX Onchain OS Payment) as a switch-network payment option
//     xlayer.api_key         (string) — OKX API Key
//     xlayer.api_secret      (string) — OKX API Secret (signing key)
//     xlayer.passphrase      (string) — OKX API passphrase
//     xlayer.return_url      (string) — optional default browser return URL after payment
//     xlayer.timeout_seconds (int)    — outbound X Layer API timeout in seconds
//     xlayer.to_address      (string) — merchant receiving address sent in every OKX create request
//     xlayer.allow_tokens    (string) — comma-separated accepted tokens from USDC, USDT0 and USDG
//
//   - group=brand:
//     brand.checkout_name    (string) — cashier display name (preferred)
//     brand.logo_url         (string) — logo image URL
//     brand.site_title       (string) — payment page title / website title (preferred)
//     brand.success_copy     (string) — text shown on payment success (preferred)
//     brand.support_url      (string) — support / help URL
//     brand.cashier_script   (string) — optional public support widget installation snippet
//     brand.withdrawal_reminder_enabled (bool) — show the on-chain payment reminder (default false)
//     brand.payment_reminder_title (string) — optional plain-text title
//     brand.payment_reminder_body (string) — optional plain-text body supporting {amount}
//     brand.background_color (string) — checkout background color
//     brand.background_image_url (string) — checkout background image URL
//     brand.site_name        (string) — legacy cashier/site display name
//     brand.page_title       (string) — legacy payment page title
//     brand.pay_success_text (string) — legacy success text
//
//   - group=system:
//     system.order_expiration_time (int) — order expiry in minutes
//     system.amount_precision      (int) — payment amount precision, 2-6 decimals (default 2)
//     system.log_level             (string) — runtime log level: debug, info, warn, error (default error)
type SettingUpsertItem struct {
	Group string      `json:"group" enums:"brand,rate,system,epay,okpay,xlayer" example:"epay"`
	Key   string      `json:"key" example:"epay.default_network"`
	Value interface{} `json:"value"`
	Type  string      `json:"type" enums:"string,int,bool,json" example:"string"`
}

// SettingsUpsertRequest is the payload for batch upserting settings.
type SettingsUpsertRequest struct {
	Items []SettingUpsertItem `json:"items" validate:"required"`
}

// ListSettings returns all rows, optionally filtered by group.
// @Summary      List settings
// @Description  Returns all settings, optionally filtered by group.
// @Description  Available groups: brand, rate, system, epay, okpay, xlayer.
// @Description  See SettingUpsertItem for the full list of supported keys per group.
// @Tags         Admin Settings
// @Security     AdminJWT
// @Produce      json
// @Param        group query string false "Group filter (brand|rate|system|epay|okpay|xlayer)"
// @Success      200 {object} response.ApiResponse{data=[]mdb.Setting}
// @Failure      400 {object} response.ApiResponse
// @Router       /admin/api/v1/settings [get]
func (c *BaseAdminController) ListSettings(ctx echo.Context) error {
	group := strings.ToLower(strings.TrimSpace(ctx.QueryParam("group")))
	rows, err := data.ListSettingsByGroup(group)
	if err != nil {
		return c.FailJson(ctx, err)
	}
	return c.SucJson(ctx, rows)
}

// UpsertSettings batch-inserts / updates rows. Each item is treated
// independently so a malformed row in the middle doesn't drop earlier
// ones. Errors are returned per-key so the UI can surface them.
// @Summary      Upsert settings
// @Description  Batch insert/update settings. Returns per-key status; failed items include error_code for frontend i18n.
// @Description  Supported groups: brand, rate, system, epay, okpay, xlayer.
// @Description  epay group keys: epay.default_token (e.g. "usdt" or "ton", ignored when a supported type=token.network selector is supplied, empty allows status=4 placeholders), epay.default_currency (e.g. "cny", still applies when a supported type selector is supplied, empty falls back to cny), epay.default_network (e.g. "tron" or "ton", ignored when a supported type=token.network selector is supplied, empty allows status=4 placeholders).
// @Description  okpay group keys: okpay.enabled, okpay.shop_id, okpay.shop_token, okpay.api_url, okpay.callback_url, okpay.return_url, okpay.timeout_seconds, okpay.allow_tokens.
// @Description  xlayer group keys: xlayer.enabled, xlayer.api_key, xlayer.api_secret, xlayer.passphrase, xlayer.to_address, xlayer.return_url, xlayer.timeout_seconds, xlayer.allow_tokens. The Onchain OS Payment base URL is fixed to https://web3.okx.com in code; any leftover xlayer.api_url row is ignored.
// @Description  rate group keys: rate.mode (fixed|auto, default fixed), rate.cache_ttl_seconds (10-86400, default 300), rate.forced_rate_list (JSON map, e.g. {"cny":{"usdt":0.14635,"ton":0.5}}; base/coin keys are normalized to lowercase; empty is restored to the built-in CNY USDT/USDC default), rate.api_url (optional; non-empty value must be a public http/https URL), rate.adjust_percent, rate.okx_c2c_enabled.
// @Description  brand group keys: brand.checkout_name, brand.logo_url, brand.site_title, brand.success_copy, brand.support_url, brand.cashier_script, brand.background_color, brand.background_image_url, brand.withdrawal_reminder_enabled, brand.payment_reminder_title, brand.payment_reminder_body. Legacy aliases brand.site_name, brand.page_title and brand.pay_success_text are also supported.
// @Description  system group keys: system.order_expiration_time, system.amount_precision (int, 2-6, default 2), system.log_level (debug|info|warn|error, default error).
// @Tags         Admin Settings
// @Security     AdminJWT
// @Accept       json
// @Produce      json
// @Param        request body admin.SettingsUpsertRequest true "Settings payload"
// @Success      200 {object} response.ApiResponse{data=[]admin.SettingsUpsertResult}
// @Failure      400 {object} response.ApiResponse
// @Router       /admin/api/v1/settings [put]
func (c *BaseAdminController) UpsertSettings(ctx echo.Context) error {
	req := new(SettingsUpsertRequest)
	if err := ctx.Bind(req); err != nil {
		return c.FailJson(ctx, constant.ParamsMarshalErr)
	}
	if err := c.ValidateStruct(ctx, req); err != nil {
		return c.FailJson(ctx, err)
	}
	type result struct {
		Key       string `json:"key"`
		OK        bool   `json:"ok"`
		ErrorCode int    `json:"error_code,omitempty"`
		Error     string `json:"error,omitempty"`
	}
	out := make([]result, 0, len(req.Items))
	errorResult := func(key string, err error) result {
		code, msg := constant.ResolveErrno(err)
		return result{Key: key, OK: false, ErrorCode: code, Error: msg}
	}
	var telegramChanges telegramSettingChanges
	for _, item := range req.Items {
		key := strings.TrimSpace(item.Key)
		if key == "" {
			out = append(out, errorResult(item.Key, constant.SettingItemErr))
			continue
		}
		if key == mdb.SettingKeyBrandReminderTitle || key == mdb.SettingKeyBrandReminderBody || key == mdb.SettingKeyBrandCashierScript {
			text, ok := item.Value.(string)
			if !ok || !strings.EqualFold(strings.TrimSpace(item.Group), mdb.SettingGroupBrand) {
				out = append(out, errorResult(key, constant.SettingItemErr))
				continue
			}
			item.Group, item.Type = mdb.SettingGroupBrand, mdb.SettingTypeString
			item.Value = strings.TrimSpace(text)
		}
		value, err := normalizeSettingValue(item.Value)
		if err != nil {
			out = append(out, errorResult(key, constant.SettingItemErr))
			continue
		}
		value, err = normalizeAndValidateSettingItem(item.Group, key, value)
		if err != nil {
			out = append(out, errorResult(key, constant.SettingItemErr))
			continue
		}
		if key == mdb.SettingKeyStrictPayment || key == mdb.SettingKeyDetailedDiagnostics {
			item.Group = mdb.SettingGroupSystem
			item.Type = mdb.SettingTypeBool
		}
		if key == mdb.SettingKeyBrandWithdrawalReminder {
			item.Group = mdb.SettingGroupBrand
			item.Type = mdb.SettingTypeBool
		}
		if key == mdb.SettingKeyAmountPrecision {
			item.Group = mdb.SettingGroupSystem
			item.Type = mdb.SettingTypeInt
		}
		if key == mdb.SettingKeyRateForcedRateList {
			item.Group = mdb.SettingGroupRate
			item.Type = mdb.SettingTypeJSON
		}
		if key == mdb.SettingKeyRateMode {
			item.Group = mdb.SettingGroupRate
			item.Type = mdb.SettingTypeString
		}
		if key == mdb.SettingKeyRateCacheTTLSeconds {
			item.Group = mdb.SettingGroupRate
			item.Type = mdb.SettingTypeInt
		}
		if key == mdb.SettingKeySystemLogLevel {
			item.Group = mdb.SettingGroupSystem
			item.Type = mdb.SettingTypeString
		}
		telegramChanged := strings.HasPrefix(key, "system.telegram_") &&
			strings.TrimSpace(data.GetSettingString(key, "")) != strings.TrimSpace(value)
		if err := data.SetSetting(item.Group, key, value, item.Type); err != nil {
			out = append(out, errorResult(key, err))
			continue
		}
		if key == mdb.SettingKeySystemLogLevel {
			if err := appLog.SetLevel(value); err != nil {
				out = append(out, errorResult(key, err))
				continue
			}
		}
		if telegramChanged {
			telegramChanges.record(key)
		}
		out = append(out, result{Key: key, OK: true})
	}
	if err := data.EnsureDefaultForcedRateList(); err != nil {
		out = append(out, errorResult(mdb.SettingKeyRateForcedRateList, err))
	}

	telegramChanges.apply()

	return c.SucJson(ctx, out)
}

// Push notification preferences and the command bot share only the system credentials.
type telegramSettingChanges struct {
	credentials   bool
	notifications bool
}

func (changes *telegramSettingChanges) record(key string) {
	switch key {
	case "system.telegram_bot_token", "system.telegram_chat_id":
		changes.credentials = true
		changes.notifications = true
	case "system.telegram_payment_notice_enabled", "system.telegram_abnormal_notice_enabled":
		changes.notifications = true
	}
}

func (changes telegramSettingChanges) apply() {
	if changes.notifications {
		dao.SyncTelegramChannelFromSettings()
	}
	if changes.credentials {
		telegram.ReloadBotAsync("command bot settings changed")
	}
}

func normalizeSettingValue(value interface{}) (string, error) {
	switch v := value.(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return "", fmt.Errorf("value must be JSON serializable")
		}
		return string(b), nil
	}
}

func normalizeAndValidateSettingItem(group, key, value string) (string, error) {
	switch key {
	case mdb.SettingKeyXLayerToAddress:
		value = strings.TrimSpace(value)
		if group != mdb.SettingGroupXLayer || (value != "" && (!ethcommon.IsHexAddress(value) || !strings.HasPrefix(value, "0x") || ethcommon.HexToAddress(value) == (ethcommon.Address{}))) {
			return value, fmt.Errorf("invalid X Layer receiving address")
		}
		return value, nil
	case mdb.SettingKeyXLayerAllowTokens:
		if group != mdb.SettingGroupXLayer {
			return value, fmt.Errorf("invalid X Layer settings group")
		}
		var tokens []string
		for _, item := range strings.Split(value, ",") {
			symbol := strings.ToUpper(strings.TrimSpace(item))
			switch symbol {
			case "":
				continue
			case "USDC", "USDT0", "USDG":
				if !slices.Contains(tokens, symbol) {
					tokens = append(tokens, symbol)
				}
			default:
				return value, fmt.Errorf("unsupported X Layer token")
			}
		}
		return strings.Join(tokens, ","), nil
	case mdb.SettingKeyStrictPayment, mdb.SettingKeyDetailedDiagnostics:
		if group != mdb.SettingGroupSystem || (value != "true" && value != "false") {
			return value, fmt.Errorf("%s requires a system boolean", key)
		}
	case mdb.SettingKeyBrandWithdrawalReminder:
		if !strings.EqualFold(strings.TrimSpace(group), mdb.SettingGroupBrand) {
			return value, fmt.Errorf("%s must use group %s", key, mdb.SettingGroupBrand)
		}
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "true":
			return "true", nil
		case "false":
			return "false", nil
		default:
			return value, fmt.Errorf("%s must be true or false", key)
		}
	case mdb.SettingKeyAmountPrecision:
		if strings.ToLower(strings.TrimSpace(group)) != mdb.SettingGroupSystem {
			return value, fmt.Errorf("%s must use group %s", key, mdb.SettingGroupSystem)
		}
		precision, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			return value, fmt.Errorf("%s must be an integer", key)
		}
		if precision < data.MinAmountPrecision || precision > data.MaxAmountPrecision {
			return value, fmt.Errorf("%s must be between %d and %d", key, data.MinAmountPrecision, data.MaxAmountPrecision)
		}
	case mdb.SettingKeyRateForcedRateList:
		normalized, err := normalizeForcedRateListSetting(group, key, value)
		if err != nil {
			return value, err
		}
		return normalized, nil
	case mdb.SettingKeyRateApiUrl:
		if strings.ToLower(strings.TrimSpace(group)) != mdb.SettingGroupRate {
			return value, fmt.Errorf("%s must use group %s", key, mdb.SettingGroupRate)
		}
		if strings.TrimSpace(value) == "" {
			return "", nil
		}
		if err := security.ValidatePublicHTTPURL(value); err != nil {
			return value, fmt.Errorf("%s invalid: %w", key, err)
		}
	case mdb.SettingKeyRateMode:
		if strings.ToLower(strings.TrimSpace(group)) != mdb.SettingGroupRate {
			return value, fmt.Errorf("%s must use group %s", key, mdb.SettingGroupRate)
		}
		mode := strings.ToLower(strings.TrimSpace(value))
		if mode != config.RateModeFixed && mode != config.RateModeAuto {
			return value, fmt.Errorf("%s must be fixed or auto", key)
		}
		return mode, nil
	case mdb.SettingKeyRateCacheTTLSeconds:
		if strings.ToLower(strings.TrimSpace(group)) != mdb.SettingGroupRate {
			return value, fmt.Errorf("%s must use group %s", key, mdb.SettingGroupRate)
		}
		ttl, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || ttl < config.MinRateCacheTTLSeconds || ttl > config.MaxRateCacheTTLSeconds {
			return value, fmt.Errorf("%s must be between %d and %d", key, config.MinRateCacheTTLSeconds, config.MaxRateCacheTTLSeconds)
		}
		return strconv.Itoa(ttl), nil
	case mdb.SettingKeySystemLogLevel:
		if strings.ToLower(strings.TrimSpace(group)) != mdb.SettingGroupSystem {
			return value, fmt.Errorf("%s must use group %s", key, mdb.SettingGroupSystem)
		}
		normalized, err := appLog.NormalizeLevel(value)
		if err != nil {
			return value, err
		}
		return normalized, nil
	}
	return value, nil
}

type RateRefreshRequest struct {
	Bases []string `json:"bases" binding:"max=20" example:"cny,usd"`
}

// RateStatus returns the effective rate configuration and persisted cache.
// @Summary      Get rate cache status
// @Description  Returns effective auto/fixed settings and refresh state for configured currencies and currencies used by orders.
// @Tags         Admin Settings
// @Security     AdminJWT
// @Produce      json
// @Success      200 {object} response.ApiResponse{data=config.RateStatus}
// @Failure      400 {object} response.ApiResponse
// @Router       /admin/api/v1/settings/rate/status [get]
func (c *BaseAdminController) RateStatus(ctx echo.Context) error {
	status := config.GetRateStatus()
	bases, err := rateBasesInUse(status)
	if err != nil {
		return c.FailJson(ctx, err)
	}
	used := make(map[string]struct{}, len(bases))
	for _, base := range bases {
		used[base] = struct{}{}
	}
	cached := make(map[string]config.RateBaseStatus, len(status.Bases))
	for _, base := range status.Bases {
		cached[base.Base] = base
	}
	filtered := make([]config.RateBaseStatus, 0, len(used))
	for _, base := range bases {
		if snapshot, ok := cached[base]; ok {
			filtered = append(filtered, snapshot)
		} else if status.Mode == config.RateModeAuto {
			filtered = append(filtered, config.RateBaseStatus{Base: base, Rates: map[string]float64{}, IsStale: true})
		}
	}
	status.Bases = filtered
	return c.SucJson(ctx, status)
}

// rateBasesInUse is the bounded default set for status and manual refresh:
// explicit fixed-rate configuration and currencies used by orders. Historical
// cache-only rows remain persisted but are not shown or retried by default.
func rateBasesInUse(status config.RateStatus) ([]string, error) {
	set := make(map[string]struct{})
	add := func(base string) {
		base = strings.ToLower(strings.TrimSpace(base))
		if validRateBase(base) {
			set[base] = struct{}{}
		}
	}
	for _, base := range config.ConfiguredRateBases() {
		add(base)
	}
	currencies, err := data.ListOrderCurrencies()
	if err != nil {
		return nil, err
	}
	for _, currency := range currencies {
		add(currency)
	}
	if len(set) == 0 {
		set["cny"] = struct{}{}
	}
	bases := make([]string, 0, len(set))
	for base := range set {
		bases = append(bases, base)
	}
	sort.Strings(bases)
	return bases, nil
}

// RefreshRates forces one or more base-currency cache refreshes.
// @Summary      Refresh external rate cache
// @Description  Forces refreshes for the requested base currencies. With an empty body, refreshes only configured bases and currencies used by orders; historical cache-only entries are ignored. Per-base API failures are returned as result rows while prior successful rates remain cached. Successful partial responses update returned coins and retain previously successful coins omitted by the provider.
// @Tags         Admin Settings
// @Security     AdminJWT
// @Accept       json
// @Produce      json
// @Param        request body admin.RateRefreshRequest false "Optional base currencies"
// @Success      200 {object} response.ApiResponse{data=[]config.RateRefreshResult}
// @Failure      400 {object} response.ApiResponse
// @Router       /admin/api/v1/settings/rate/refresh [post]
func (c *BaseAdminController) RefreshRates(ctx echo.Context) error {
	req := new(RateRefreshRequest)
	if err := ctx.Bind(req); err != nil && err != io.EOF {
		return c.FailJson(ctx, constant.ParamsMarshalErr)
	}
	bases := req.Bases
	useKnownBases := len(bases) == 0
	if useKnownBases {
		var err error
		bases, err = rateBasesInUse(config.GetRateStatus())
		if err != nil {
			return c.FailJson(ctx, err)
		}
	}
	if !useKnownBases && len(bases) > 20 {
		return c.FailJson(ctx, constant.ParamsMarshalErr)
	}
	seen := make(map[string]struct{}, len(bases))
	normalized := make([]string, 0, len(bases))
	for _, base := range bases {
		base = strings.ToLower(strings.TrimSpace(base))
		if !validRateBase(base) {
			if useKnownBases {
				continue
			}
			return c.FailJson(ctx, constant.ParamsMarshalErr)
		}
		if _, ok := seen[base]; ok {
			continue
		}
		seen[base] = struct{}{}
		normalized = append(normalized, base)
	}
	if len(normalized) == 0 {
		normalized = append(normalized, "cny")
	}
	results := make([]config.RateRefreshResult, len(normalized))
	var wg sync.WaitGroup
	concurrency := make(chan struct{}, 5)
	for index, base := range normalized {
		wg.Add(1)
		go func(index int, base string) {
			defer wg.Done()
			concurrency <- struct{}{}
			defer func() { <-concurrency }()
			results[index] = config.RefreshRateBase(base, true)
		}(index, base)
	}
	wg.Wait()
	return c.SucJson(ctx, results)
}

func validRateBase(base string) bool {
	if len(base) < 2 || len(base) > 16 {
		return false
	}
	for _, char := range base {
		if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '-' && char != '_' {
			return false
		}
	}
	return true
}

func normalizeForcedRateListSetting(group, key, value string) (string, error) {
	if strings.ToLower(strings.TrimSpace(group)) != mdb.SettingGroupRate {
		return value, fmt.Errorf("%s must use group %s", key, mdb.SettingGroupRate)
	}
	if strings.TrimSpace(value) == "" {
		return "", nil
	}

	var rates map[string]map[string]float64
	if err := json.Unmarshal([]byte(value), &rates); err != nil {
		return value, fmt.Errorf("%s must be valid JSON object", key)
	}

	normalized := make(map[string]map[string]float64, len(rates))
	for base, coins := range rates {
		normalizedBase := strings.ToLower(strings.TrimSpace(base))
		if normalizedBase == "" {
			return value, fmt.Errorf("%s base currency must not be empty", key)
		}
		if coins == nil {
			return value, fmt.Errorf("%s.%s must be an object", key, base)
		}
		normalizedCoins, ok := normalized[normalizedBase]
		if !ok {
			normalizedCoins = make(map[string]float64, len(coins))
			normalized[normalizedBase] = normalizedCoins
		}
		for coin, rate := range coins {
			normalizedCoin := strings.ToLower(strings.TrimSpace(coin))
			if normalizedCoin == "" {
				return value, fmt.Errorf("%s coin must not be empty", key)
			}
			if rate < 0 {
				return value, fmt.Errorf("%s.%s.%s must be >= 0", key, base, coin)
			}
			if _, exists := normalizedCoins[normalizedCoin]; exists {
				return value, fmt.Errorf("%s.%s.%s is duplicated after normalization", key, normalizedBase, normalizedCoin)
			}
			normalizedCoins[normalizedCoin] = rate
		}
	}

	normalizedValue, err := json.Marshal(normalized)
	if err != nil {
		return value, fmt.Errorf("%s must be JSON serializable", key)
	}
	return string(normalizedValue), nil
}

// DeleteSetting removes one row. The next read of that key will fall
// back to the hardcoded default (see settings_data.GetSetting*).
// @Summary      Delete setting
// @Description  Remove a setting by key (falls back to default). Deleting system.log_level immediately resets runtime logging to error.
// @Tags         Admin Settings
// @Security     AdminJWT
// @Produce      json
// @Param        key path string true "Setting key"
// @Success      200 {object} response.ApiResponse
// @Failure      400 {object} response.ApiResponse
// @Router       /admin/api/v1/settings/{key} [delete]
func (c *BaseAdminController) DeleteSetting(ctx echo.Context) error {
	key := strings.TrimSpace(ctx.Param("key"))
	if key == "" {
		return c.SucJson(ctx, nil)
	}
	var telegramChanges telegramSettingChanges
	if strings.HasPrefix(key, "system.telegram_") && data.GetSettingString(key, "") != "" {
		telegramChanges.record(key)
	}
	if err := data.DeleteSetting(key); err != nil {
		return c.FailJson(ctx, err)
	}
	telegramChanges.apply()
	if key == mdb.SettingKeyRateForcedRateList {
		if err := data.EnsureDefaultForcedRateList(); err != nil {
			return c.FailJson(ctx, err)
		}
	}
	if key == mdb.SettingKeySystemLogLevel {
		if err := appLog.SetLevel(mdb.SettingDefaultSystemLogLevel); err != nil {
			return c.FailJson(ctx, err)
		}
	}
	return c.SucJson(ctx, nil)
}
