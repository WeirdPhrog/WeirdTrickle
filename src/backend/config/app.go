package config

import (
	"strconv"
	"time"
)

type App struct {
	HTTPWeb                    *HTTPWeb   `yaml:"httpWeb"`
	DNSProxy                   *DNSProxy  `yaml:"dnsProxy"`
	Netfilter                  *Netfilter `yaml:"netfilter"`
	Link                       *[]string  `yaml:"link"`
	ShowAllInterfaces          *bool      `yaml:"showAllInterfaces"`
	LogLevel                   *string    `yaml:"logLevel"`
	SubscriptionFetchInterface *string    `yaml:"subscriptionFetchInterface"`
}

type HTTPWeb struct {
	Enabled      *bool          `yaml:"enabled"`
	Auth         *Auth          `yaml:"auth"`
	Host         *HTTPWebServer `yaml:"host"`
	Skin         *string        `yaml:"skin"`
	AllowedHosts *[]string      `yaml:"allowedHosts,omitempty"`
}

type Auth struct {
	Enabled *bool `yaml:"enabled"`
}

type HTTPWebServer struct {
	Address *string `yaml:"address"`
	Port    *uint16 `yaml:"port"`
}

type DNSProxy struct {
	Host            *DNSProxyServer `yaml:"host"`
	Upstream        *DNSProxyServer `yaml:"upstream"`
	DisableRemap53  *bool           `yaml:"disableRemap53"`
	DisableFakePTR  *bool           `yaml:"disableFakePTR"`
	DisableDropAAAA *bool           `yaml:"disableDropAAAA"`
	MaxIdleConns    *uint           `yaml:"maxIdleConns"`
	MaxConcurrent   *uint           `yaml:"maxConcurrent"`
	Timeout         *string         `yaml:"timeout"`
}

type DNSProxyServer struct {
	Address *string `yaml:"address"`
	Port    *uint16 `yaml:"port"`
}

type Netfilter struct {
	IPTables            *IPTables `yaml:"iptables"`
	IPSet               *IPSet    `yaml:"ipset"`
	DisableIPv4         *bool     `yaml:"disableIPv4"`
	DisableIPv6         *bool     `yaml:"disableIPv6"`
	StartMarkTableIndex *uint32   `yaml:"startMarkTableIndex"`
}

type IPTables struct {
	ChainPrefix *string `yaml:"chainPrefix"`
}

type IPSet struct {
	TablePrefix   *string `yaml:"tablePrefix"`
	AdditionalTTL *string `yaml:"additionalTTL"`
}

// Early configs used bare millisecond or second counts. Explicit units
// are authoritative, even below one legacy unit.
func ParseDuration(value string, legacyUnit string) (time.Duration, error) {
	if _, err := strconv.ParseInt(value, 10, 64); err == nil {
		value += legacyUnit
	}
	return time.ParseDuration(value)
}
