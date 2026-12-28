package config

import (
	"slices"
	"testing"

	"github.com/spf13/viper"
)

func TestAdminCORSAllowedOriginsAndMatching(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	t.Setenv(AdminCORSOriginsEnvKey, "")

	t.Run("empty app_uri and empty whitelist disallow all cross-origin requests", func(t *testing.T) {
		viper.Reset()
		if got := AdminCORSAllowedOrigins(); len(got) != 0 {
			t.Fatalf("allowed origins = %v, want empty", got)
		}
		for _, origin := range []string{
			"https://example.com",
			"http://localhost:8080",
			"null",
			"*",
		} {
			if IsAdminCORSOriginAllowed(origin) {
				t.Fatalf("origin %q unexpectedly allowed when whitelist is empty", origin)
			}
		}
	})

	t.Run("app_uri extracts scheme host port and ignores path", func(t *testing.T) {
		viper.Reset()
		viper.Set("app_uri", "https://Pay.Example.com:443/epusdt/admin/")

		want := []string{"https://pay.example.com"}
		if got := AdminCORSAllowedOrigins(); !slices.Equal(got, want) {
			t.Fatalf("allowed origins = %v, want %v", got, want)
		}
		if !IsAdminCORSOriginAllowed("https://pay.example.com") {
			t.Fatal("expected exact app_uri origin to be allowed")
		}
		if !IsAdminCORSOriginAllowed("https://PAY.EXAMPLE.COM:443") {
			t.Fatal("expected canonicalized default-port origin to be allowed")
		}
		for _, rejected := range []string{
			"http://pay.example.com",
			"https://pay.example.com:8443",
			"https://pay.example.com.evil.com",
			"https://pay.example.com/epusdt",
			"https://evil.com",
			"null",
			"*",
		} {
			if IsAdminCORSOriginAllowed(rejected) {
				t.Fatalf("origin %q should be rejected", rejected)
			}
		}
	})

	t.Run("admin_cors_origins appends valid origins and rejects wildcards", func(t *testing.T) {
		viper.Reset()
		viper.Set("app_uri", "http://localhost:8080/pay")
		viper.Set(AdminCORSOriginsConfigKey, "*, https://*.example.com, https://admin.example.com/, http://127.0.0.1:5173, https://admin.example.com, ftp://files.example.com, https://user@bad.example.com, https://bad.example.com/subpath")

		want := []string{
			"http://localhost:8080",
			"https://admin.example.com",
			"http://127.0.0.1:5173",
		}
		if got := AdminCORSAllowedOrigins(); !slices.Equal(got, want) {
			t.Fatalf("allowed origins = %v, want %v", got, want)
		}
		if !IsAdminCORSOriginAllowed("https://admin.example.com") {
			t.Fatal("expected configured extra origin to be allowed")
		}
		if !IsAdminCORSOriginAllowed("http://127.0.0.1:5173") {
			t.Fatal("expected second configured extra origin to be allowed")
		}
		if IsAdminCORSOriginAllowed("https://sub.example.com") {
			t.Fatal("wildcard entry must not match subdomain")
		}
		if IsAdminCORSOriginAllowed("https://evil.example") {
			t.Fatal("unlisted origin must be rejected")
		}
	})

	t.Run("ADMIN_CORS_ORIGINS env overrides viper key while keeping app_uri", func(t *testing.T) {
		viper.Reset()
		viper.Set("app_uri", "https://app.example.com")
		viper.Set(AdminCORSOriginsConfigKey, "https://from-viper.example.com")
		t.Setenv(AdminCORSOriginsEnvKey, "https://from-env.example.com:8443, *")

		want := []string{
			"https://app.example.com",
			"https://from-env.example.com:8443",
		}
		if got := AdminCORSAllowedOrigins(); !slices.Equal(got, want) {
			t.Fatalf("allowed origins = %v, want %v", got, want)
		}
		if !IsAdminCORSOriginAllowed("https://from-env.example.com:8443") {
			t.Fatal("expected env origin to be allowed")
		}
		if IsAdminCORSOriginAllowed("https://from-viper.example.com") {
			t.Fatal("expected env ADMIN_CORS_ORIGINS to override viper key")
		}
	})
}
