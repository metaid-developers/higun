package config

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/chaincfg"
	"gopkg.in/yaml.v3"
)

// 支持的链类型常量
const (
	ChainBTC  = "btc"
	ChainMVC  = "mvc"
	ChainDOGE = "doge"
)

const (
	MVCBroadcastVersionGuardModeOff           = "off"
	MVCBroadcastVersionGuardModeWarn          = "warn"
	MVCBroadcastVersionGuardModeEnforce       = "enforce"
	DefaultMVCBroadcastMinVersion       int32 = 10
)

type MVCBroadcastVersionGuardConfig struct {
	Mode       string `yaml:"mode"`        // "off" (默认) | "warn" | "enforce"
	MinVersion int32  `yaml:"min_version"` // 默认 10（<=0 时按 10 处理）
}

// EffectiveMode returns the normalized guard mode ("off", "warn", or "enforce").
func (c MVCBroadcastVersionGuardConfig) EffectiveMode() string {
	switch strings.ToLower(strings.TrimSpace(c.Mode)) {
	case MVCBroadcastVersionGuardModeWarn:
		return MVCBroadcastVersionGuardModeWarn
	case MVCBroadcastVersionGuardModeEnforce:
		return MVCBroadcastVersionGuardModeEnforce
	default:
		return MVCBroadcastVersionGuardModeOff
	}
}

// EffectiveMinVersion returns the configured minimum MVC transaction version,
// defaulting to DefaultMVCBroadcastMinVersion when unset or non-positive.
func (c MVCBroadcastVersionGuardConfig) EffectiveMinVersion() int32 {
	if c.MinVersion <= 0 {
		return DefaultMVCBroadcastMinVersion
	}
	return c.MinVersion
}

type RPCConfig struct {
	Chain    string `yaml:"chain"`
	Host     string `yaml:"host"`
	Port     string `yaml:"port"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
}

type WalletGatewayConfig struct {
	Enabled                  bool                                `yaml:"enabled"`
	TimeoutSeconds           int                                 `yaml:"timeout_seconds"`
	MVCBroadcastVersionGuard MVCBroadcastVersionGuardConfig      `yaml:"mvc_broadcast_version_guard"`
	Chains                   map[string]WalletGatewayChainConfig `yaml:"chains"`
}

type WalletGatewayChainConfig struct {
	Enabled       bool                       `yaml:"enabled"`
	CoreURL       string                     `yaml:"core_url"`
	BroadcastPath string                     `yaml:"broadcast_path"`
	FeeRate       WalletGatewayFeeRateConfig `yaml:"fee_rate"`
}

type WalletGatewayFeeRateConfig struct {
	Unit    string `yaml:"unit"`
	Slow    int64  `yaml:"slow"`
	Normal  int64  `yaml:"normal"`
	Fast    int64  `yaml:"fast"`
	Default string `yaml:"default"`
}

type DiagnosticsConfig struct {
	Enabled                    bool    `yaml:"enabled"`
	Bind                       string  `yaml:"bind"`
	PprofEnabled               bool    `yaml:"pprof_enabled"`
	ExpvarEnabled              bool    `yaml:"expvar_enabled"`
	SampleIntervalSeconds      int     `yaml:"sample_interval_seconds"`
	ProfileDir                 string  `yaml:"profile_dir"`
	HighWaterProfilePercents   []int   `yaml:"high_water_profile_percents"`
	MemoryLogEveryNBlocks      int     `yaml:"memory_log_every_n_blocks"`
	MemoryCheckpointMinPercent float64 `yaml:"memory_checkpoint_min_percent"`
}

type MemoryBudgetConfig struct {
	UseCgroupLimit        bool    `yaml:"use_cgroup_limit"`
	UseCgroupForGoLimit   bool    `yaml:"use_cgroup_for_go_limit"`
	GoMemoryLimitPercent  float64 `yaml:"go_memory_limit_percent"`
	GOGC                  int     `yaml:"gogc"`
	PebbleCachePercent    float64 `yaml:"pebble_cache_percent"`
	PebbleMemTablePercent float64 `yaml:"pebble_memtable_percent"`
	ReservePercent        float64 `yaml:"reserve_percent"`
	MainStoreCount        int     `yaml:"main_store_count"`
	CgroupRoot            string  `yaml:"cgroup_root"`
	ForceCgroupLimitBytes int64   `yaml:"force_cgroup_limit_bytes"`
}

// AddressQueryConfig controls request coalescing, short-TTL caching, and
// heavy-row concurrency isolation for address query endpoints (/utxos,
// /balance, /utxos/spend, /utxos/history). All features default to disabled
// (false / 0) so existing deployments preserve zero behavior change until
// explicitly enabled.
type AddressQueryConfig struct {
	SingleflightEnabled    bool  `yaml:"singleflight_enabled"`
	CacheTTLMS             int   `yaml:"cache_ttl_ms"`
	CacheMaxEntries        int   `yaml:"cache_max_entries"`
	CacheMaxBytes          int64 `yaml:"cache_max_bytes"`
	HeavyRowThresholdBytes int   `yaml:"heavy_row_threshold_bytes"`
	HeavyMaxConcurrency    int   `yaml:"heavy_max_concurrency"`
	HeavyMaxWaitMS         int   `yaml:"heavy_max_wait_ms"`
	RetryAfterSeconds      int   `yaml:"retry_after_seconds"`
}

// APIServerConfig configures HTTP server timeouts, graceful shutdown, and
// optional structured access logging. Zero timeout fields keep Go's default
// (unlimited) so unchanged configs preserve exact existing behavior.
type APIServerConfig struct {
	ReadHeaderTimeoutSeconds int  `yaml:"read_header_timeout_seconds"`
	ReadTimeoutSeconds       int  `yaml:"read_timeout_seconds"`
	WriteTimeoutSeconds      int  `yaml:"write_timeout_seconds"`
	IdleTimeoutSeconds       int  `yaml:"idle_timeout_seconds"`
	ShutdownTimeoutSeconds   int  `yaml:"shutdown_timeout_seconds"`
	AccessLogEnabled         bool `yaml:"access_log_enabled"`
	AccessLogHashAddress     bool `yaml:"access_log_hash_address"`
}

var GlobalConfig *Config
var GlobalNetwork *chaincfg.Params

type Config struct {
	Chain                   string   `yaml:"chain"` // 新增: 链类型标识
	Network                 string   `yaml:"network"`
	DataDir                 string   `yaml:"data_dir"`
	BlockInfoIndexer        bool     `yaml:"block_info_indexer"`
	BlockFilesEnabled       bool     `yaml:"block_files_enabled"` // 是否启用区块归档文件，关闭可提升索引速度
	BlockFilesDir           string   `yaml:"block_files_dir"`
	BackupDir               string   `yaml:"backup_dir"`
	ShardCount              int      `yaml:"shard_count"`
	BatchSize               int      `yaml:"batch_size"`
	OnceTxCount             int      `yaml:"once_tx_count"`
	TxConcurrency           int      `yaml:"tx_concurrency"`
	Workers                 int      `yaml:"workers"`
	MemUTXOMaxCount         int      `yaml:"mem_utxo_max_count"` // Memory UTXO cache size
	CPUCores                int      `yaml:"cpu_cores"`
	MemoryGB                int      `yaml:"memory_gb"`
	HighPerf                bool     `yaml:"high_perf"`
	SyncBaseCountEnabled    bool     `yaml:"sync_base_count_enabled"`
	SyncTouchedBalanceRows  bool     `yaml:"sync_touched_balance_rows"`
	APIPort                 string   `yaml:"api_port"`
	ZMQAddress              []string `yaml:"zmq_address"`
	ZmqReconnectInterval    int      `yaml:"zmq_reconnect_interval"`
	MemPoolCleanStartHeight int      `yaml:"mempool_clean_start_height"` // 已废弃: 现在自动判断，仅保留向后兼容
	MaxTxPerBatch           int      `yaml:"max_tx_per_batch"`
	// 余额巡检（balance patrol）：周期性抽样地址，用节点 UTXO 集验证
	// 未花费候选，发现 /balance 与节点真值的漂移即告警（只读，不自动修复）
	BalancePatrolEnabled         bool `yaml:"balance_patrol_enabled"`
	BalancePatrolIntervalMinutes int  `yaml:"balance_patrol_interval_minutes"`
	BalancePatrolAddresses       int  `yaml:"balance_patrol_addresses"`
	BalancePatrolRPCBudget       int  `yaml:"balance_patrol_rpc_budget"`
	// 破坏性管理端点(如 /blocks/reindex)的鉴权令牌:
	// 留空 = 端点直接禁用(403)；设置后请求必须携带匹配的 X-Admin-Token 请求头
	AdminToken string `yaml:"admin_token"`
	// 大区块处理策略:区块体积(字节)超过此阈值时，改用逐笔TX拉取模式，避免整块加载导致OOM
	// 默认 209715200 = 200MB；BTC/DOGE 永远不会触发（它们的块上限远小于此值）
	// 启用此功能要求节点已开启 txindex=1
	LargeBlockThresholdBytes int64 `yaml:"large_block_threshold_bytes"`
	// 大区块逐TX拉取时的并发 goroutine 数，默认 20
	LargeBlockFetchWorkers            int                 `yaml:"large_block_fetch_workers"`
	MVCTxIDAliasBackfillEnabled       bool                `yaml:"mvc_txid_alias_backfill_enabled"`
	MVCTxIDAliasBackfillStartHeight   int                 `yaml:"mvc_txid_alias_backfill_start_height"`
	MVCTxIDAliasBackfillBatchSize     int                 `yaml:"mvc_txid_alias_backfill_batch_size"`
	MVCTxIDAliasBackfillWorkers       int                 `yaml:"mvc_txid_alias_backfill_workers"`
	MVCTxIDAliasBackfillRetryAttempts int                 `yaml:"mvc_txid_alias_backfill_retry_attempts"`
	MVCTxIDAliasBackfillRetryDelayMS  int                 `yaml:"mvc_txid_alias_backfill_retry_delay_ms"`
	UTXOValidationEnabled             bool                `yaml:"utxo_validation_enabled"`
	UTXOValidationConcurrency         int                 `yaml:"utxo_validation_concurrency"`
	UTXOValidationRPCTimeoutSeconds   int                 `yaml:"utxo_validation_rpc_timeout_seconds"`
	UTXOValidationCacheEnabled        bool                `yaml:"utxo_validation_cache_enabled"`
	UTXOValidationCacheMaxEntries     int                 `yaml:"utxo_validation_cache_max_entries"`
	UTXOValidationCacheUnspentTTLMS   int                 `yaml:"utxo_validation_cache_unspent_ttl_ms"`
	UTXOValidationCacheSpentTTLMS     int                 `yaml:"utxo_validation_cache_spent_ttl_ms"`
	UTXOValidationMaxPerRequest       int                 `yaml:"utxo_validation_max_per_request"`
	UTXOValidationRPCBatchSize        int                 `yaml:"utxo_validation_rpc_batch_size"`
	// MVC swap 数据层(docs/swap-pool-data-requirements.md R4a):按白名单索引
	// 合约(非标准脚本)UTXO。swap_script_hashes 为完整锁定脚本的 sha256 hex
	// 列表(精确匹配);swap_codehashes 为脚本代码前缀的 hash160 hex 列表——
	// 按 MetaContract proto 惯例(同 mvc-labs token-core 的 getScriptCodeHash):
	// 可变状态位于距脚本尾部定长偏移的数据段内,故 code=script[:len-DATA_LEN]、
	// codeHash=hash160(code),同一合约的不同实例(状态不同)命中同一 codehash。
	// swap_code_tail_len 即该合约的 DATA_LEN(=RAW_DATA_LEN+OP_PUSH_LEN,字节),
	// 见 mvcswap-core tslib proto。已知值: tokenSwapProto(V2 swap)=207,
	// swapV2Proto(range 池)=384;自研合约实例按其 proto 常量配置。
	// 两者任一命中即入库,查询以 sha256(全脚本) 为 scripthash 主键。
	// 白名单只在进程启动时加载:修改后需重启;新增白名单前的历史区块需
	// 重放(从池子 genesis 起按区间 reindex,或 reset=true 全量)才入库。
	SwapIndexEnabled  bool     `yaml:"swap_index_enabled"`
	SwapScriptHashes  []string `yaml:"swap_script_hashes"`
	SwapCodehashes    []string `yaml:"swap_codehashes"`
	SwapCodeTailLen   int      `yaml:"swap_code_tail_len"`
	// MVC Orderbook V2 合约族白名单索引（支持多组 codehash + tail_len）
	OrderbookIndexEnabled bool                      `yaml:"orderbook_index_enabled"`
	OrderbookContracts    []OrderbookContractConfig `yaml:"orderbook_contracts"`
	// MVC 广播交易最低版本策略（仅 chain=mvc 生效；mode 默认 "off"）
	MVCBroadcastVersionGuard MVCBroadcastVersionGuardConfig `yaml:"mvc_broadcast_version_guard"`
	RPC                               RPCConfig           `yaml:"rpc"`
	Wallet                            WalletGatewayConfig `yaml:"wallet"`
	Diagnostics                       DiagnosticsConfig   `yaml:"diagnostics"`
	MemoryBudget                      MemoryBudgetConfig  `yaml:"memory_budget"`
	AddressQuery                      AddressQueryConfig  `yaml:"address_query"`
	APIServer                         APIServerConfig     `yaml:"api_server"`
}

// OrderbookContractConfig describes one whitelisted MetaContract family for
// MVC Orderbook V2 indexing (code = script[:len-TailLen], codehash = hash160(code)).
type OrderbookContractConfig struct {
	Name     string `yaml:"name"`
	Codehash string `yaml:"codehash"`
	TailLen  int    `yaml:"tail_len"`
}

func (c *Config) GetChainParams() (*chaincfg.Params, error) {
	// 对于 DOGE 链，返回 nil，让调用者使用 adapter 的 GetChainParams()
	// 或者使用专门的 DOGE 参数
	if c.Chain == ChainDOGE {
		// DOGE 使用自定义参数，在 blockchain/adapter_doge.go 中定义
		// 这里返回一个占位符，实际使用时应该用 adapter.GetChainParams()
		return &chaincfg.Params{
			Name:             "dogecoin-mainnet",
			PubKeyHashAddrID: 0x1e, // 'D' addresses
			ScriptHashAddrID: 0x16, // '9' or 'A' addresses
		}, nil
	}

	switch c.Network {
	case "mainnet":
		return &chaincfg.MainNetParams, nil
	case "testnet":
		return &chaincfg.TestNet3Params, nil
	case "regtest":
		return &chaincfg.RegressionNetParams, nil
	default:
		return nil, fmt.Errorf("unknown network: %s", c.Network)
	}
}

// ValidateChain 验证链配置
func (c *Config) ValidateChain() error {
	if c.Chain == "" {
		return fmt.Errorf("chain field is required")
	}

	supportedChains := map[string]bool{
		ChainBTC:  true,
		ChainMVC:  true,
		ChainDOGE: true,
	}

	if !supportedChains[c.Chain] {
		return fmt.Errorf("unsupported chain: %s, supported chains: btc, mvc, doge", c.Chain)
	}

	if c.Chain != c.RPC.Chain {
		return fmt.Errorf("chain mismatch: config.chain=%s but rpc.chain=%s", c.Chain, c.RPC.Chain)
	}

	return nil
}

// GetChainName 获取链名称
func (c *Config) GetChainName() string {
	if c.Chain != "" {
		return c.Chain
	}
	if c.RPC.Chain != "" {
		return c.RPC.Chain
	}
	return ChainBTC
}

func LoadConfig(path string) (*Config, error) {
	configFlag := flag.String("config", "", "path to config file")
	flag.Parse()
	// Default config
	cfg := &Config{
		Chain:                             ChainBTC, // 默认 BTC
		Network:                           "testnet",
		DataDir:                           "data",
		BackupDir:                         "data/backups",
		ShardCount:                        16,
		APIPort:                           "8080",
		ZMQAddress:                        []string{"tcp://localhost:28332"},
		MemPoolCleanStartHeight:           0,                 // 已废弃: 自动判断最新区块时才清理
		MaxTxPerBatch:                     3000,              // Default: process up to 3000 transactions per batch
		LargeBlockThresholdBytes:          200 * 1024 * 1024, // 200MB，超过此值改用逐TX拉取
		LargeBlockFetchWorkers:            20,                // 大块逐TX拉取并发数
		MVCTxIDAliasBackfillEnabled:       true,
		MVCTxIDAliasBackfillStartHeight:   0,
		MVCTxIDAliasBackfillBatchSize:     1000,
		MVCTxIDAliasBackfillWorkers:       4,
		MVCTxIDAliasBackfillRetryAttempts: 3,
		MVCTxIDAliasBackfillRetryDelayMS:  1000,
		UTXOValidationEnabled:             true,
		UTXOValidationConcurrency:         8,
		UTXOValidationRPCTimeoutSeconds:   3,
		Diagnostics: DiagnosticsConfig{
			Enabled:                    false,
			Bind:                       "127.0.0.1:6060",
			PprofEnabled:               true,
			ExpvarEnabled:              true,
			SampleIntervalSeconds:      30,
			ProfileDir:                 "data/diagnostics",
			HighWaterProfilePercents:   []int{70, 80, 90},
			MemoryLogEveryNBlocks:      1,
			MemoryCheckpointMinPercent: 0,
		},
		MemoryBudget: MemoryBudgetConfig{
			UseCgroupLimit:        true,
			GoMemoryLimitPercent:  65,
			PebbleCachePercent:    12,
			PebbleMemTablePercent: 8,
			ReservePercent:        15,
			MainStoreCount:        5,
			CgroupRoot:            "/sys/fs/cgroup",
		},
		RPC: RPCConfig{
			Chain: ChainBTC, // 默认 BTC
			Host:  "localhost",
			Port:  "8332",
		},
		Wallet: WalletGatewayConfig{
			Enabled:        false,
			TimeoutSeconds: 10,
			Chains: map[string]WalletGatewayChainConfig{
				ChainBTC: {
					Enabled:       false,
					CoreURL:       "",
					BroadcastPath: "/btc/broadcast",
					FeeRate: WalletGatewayFeeRateConfig{
						Unit:    "sat_per_byte",
						Slow:    1,
						Normal:  3,
						Fast:    5,
						Default: "normal",
					},
				},
				ChainMVC: {
					Enabled:       false,
					CoreURL:       "",
					BroadcastPath: "/btc/broadcast",
					FeeRate: WalletGatewayFeeRateConfig{
						Unit:    "sat_per_byte",
						Slow:    1,
						Normal:  2,
						Fast:    3,
						Default: "normal",
					},
				},
				ChainDOGE: {
					Enabled:       false,
					CoreURL:       "",
					BroadcastPath: "/btc/broadcast",
					FeeRate: WalletGatewayFeeRateConfig{
						Unit:    "sat_per_byte",
						Slow:    1,
						Normal:  2,
						Fast:    5,
						Default: "normal",
					},
				},
			},
		},
		ZmqReconnectInterval: 5,
	}

	// Try to load from config file
	configPath := *configFlag
	if configPath == "" {
		configPath = path
	}
	fmt.Println("configPath", configPath)

	if _, err := os.Stat(configPath); err == nil {
		data, err := os.ReadFile(configPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read config file: %w", err)
		}

		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("failed to parse config file: %w", err)
		}
	}

	// Override with environment variables if set
	if chain := os.Getenv("CHAIN"); chain != "" {
		cfg.Chain = chain
	}
	if network := os.Getenv("NETWORK"); network != "" {
		cfg.Network = network
	}
	if dir := os.Getenv("DATA_DIR"); dir != "" {
		cfg.DataDir = dir
	}
	if backupDir := os.Getenv("BACKUP_DIR"); backupDir != "" {
		cfg.BackupDir = backupDir
	}
	if user := os.Getenv("RPC_USER"); user != "" {
		cfg.RPC.User = user
	}
	if pass := os.Getenv("RPC_PASS"); pass != "" {
		cfg.RPC.Password = pass
	}
	if host := os.Getenv("RPC_HOST"); host != "" {
		cfg.RPC.Host = host
	}
	if port := os.Getenv("RPC_PORT"); port != "" {
		cfg.RPC.Port = port
	}
	if enabled := os.Getenv("UTXO_VALIDATION_ENABLED"); enabled != "" {
		if val, err := strconv.ParseBool(enabled); err == nil {
			cfg.UTXOValidationEnabled = val
		}
	}
	if concurrency := os.Getenv("UTXO_VALIDATION_CONCURRENCY"); concurrency != "" {
		val, err := strconv.Atoi(concurrency)
		if err == nil && val > 0 {
			cfg.UTXOValidationConcurrency = val
		}
	}
	if timeout := os.Getenv("UTXO_VALIDATION_RPC_TIMEOUT_SECONDS"); timeout != "" {
		val, err := strconv.Atoi(timeout)
		if err == nil && val > 0 {
			cfg.UTXOValidationRPCTimeoutSeconds = val
		}
	}
	if zmq := os.Getenv("ZMQ_ADDRESS"); zmq != "" {
		cfg.ZMQAddress = strings.Split(zmq, ",")
	}
	if startHeight := os.Getenv("MEMPOOL_CLEAN_START_HEIGHT"); startHeight != "" {
		height, err := strconv.Atoi(startHeight)
		if err == nil && height >= 0 {
			cfg.MemPoolCleanStartHeight = height
		}
	}
	if enabled := os.Getenv("WALLET_GATEWAY_ENABLED"); enabled != "" {
		if val, err := strconv.ParseBool(enabled); err == nil {
			cfg.Wallet.Enabled = val
		}
	}
	if timeout := os.Getenv("WALLET_GATEWAY_TIMEOUT_SECONDS"); timeout != "" {
		val, err := strconv.Atoi(timeout)
		if err == nil && val > 0 {
			cfg.Wallet.TimeoutSeconds = val
		}
	}
	ensureWalletChainConfig(cfg)
	applyWalletChainEnv(cfg, ChainBTC, "WALLET_BTC_CORE_URL")
	applyWalletChainEnv(cfg, ChainMVC, "WALLET_MVC_CORE_URL")
	applyWalletChainEnv(cfg, ChainDOGE, "WALLET_DOGE_CORE_URL")
	applyWalletV11Env(cfg, ChainBTC, "WALLET_BTC")
	applyWalletV11Env(cfg, ChainMVC, "WALLET_MVC")
	applyWalletV11Env(cfg, ChainDOGE, "WALLET_DOGE")
	// if maxTxPerBatch := os.Getenv("MAX_TX_PER_BATCH"); maxTxPerBatch != "" {
	// 	val, err := strconv.Atoi(maxTxPerBatch)
	// 	if err == nil && val > 0 {
	// 		cfg.MaxTxPerBatch = val
	// 	}
	// }

	// 验证链配置
	if err := cfg.ValidateChain(); err != nil {
		return nil, fmt.Errorf("chain configuration validation failed: %w", err)
	}

	// 输出链信息
	fmt.Printf("Initialized for chain: %s, network: %s\n", cfg.GetChainName(), cfg.Network)
	fmt.Printf("Data directory: %s\n", cfg.DataDir)

	// Ensure data dir exists
	if err := os.MkdirAll(cfg.DataDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create data directory: %w", err)
	}
	GlobalConfig = cfg
	return cfg, nil
}

func defaultWalletChainConfig(chain string) WalletGatewayChainConfig {
	switch chain {
	case ChainMVC:
		return WalletGatewayChainConfig{
			BroadcastPath: "/btc/broadcast",
			FeeRate:       WalletGatewayFeeRateConfig{Unit: "sat_per_byte", Slow: 1, Normal: 2, Fast: 3, Default: "normal"},
		}
	case ChainDOGE:
		return WalletGatewayChainConfig{
			BroadcastPath: "/btc/broadcast",
			FeeRate:       WalletGatewayFeeRateConfig{Unit: "sat_per_byte", Slow: 1, Normal: 2, Fast: 5, Default: "normal"},
		}
	default:
		return WalletGatewayChainConfig{
			BroadcastPath: "/btc/broadcast",
			FeeRate:       WalletGatewayFeeRateConfig{Unit: "sat_per_byte", Slow: 1, Normal: 3, Fast: 5, Default: "normal"},
		}
	}
}

func ensureWalletChainConfig(cfg *Config) {
	if cfg.Wallet.TimeoutSeconds <= 0 {
		cfg.Wallet.TimeoutSeconds = 10
	}
	if strings.TrimSpace(cfg.Wallet.MVCBroadcastVersionGuard.Mode) == "" && strings.TrimSpace(cfg.MVCBroadcastVersionGuard.Mode) != "" {
		cfg.Wallet.MVCBroadcastVersionGuard = cfg.MVCBroadcastVersionGuard
	}
	if cfg.Wallet.Chains == nil {
		cfg.Wallet.Chains = make(map[string]WalletGatewayChainConfig)
	}
	for _, chain := range []string{ChainBTC, ChainMVC, ChainDOGE} {
		defaults := defaultWalletChainConfig(chain)
		chainCfg, exists := cfg.Wallet.Chains[chain]
		if !exists {
			cfg.Wallet.Chains[chain] = defaults
			continue
		}
		if strings.TrimSpace(chainCfg.BroadcastPath) == "" {
			chainCfg.BroadcastPath = defaults.BroadcastPath
		}
		if strings.TrimSpace(chainCfg.FeeRate.Unit) == "" {
			chainCfg.FeeRate.Unit = defaults.FeeRate.Unit
		}
		if chainCfg.FeeRate.Slow == 0 {
			chainCfg.FeeRate.Slow = defaults.FeeRate.Slow
		}
		if chainCfg.FeeRate.Normal == 0 {
			chainCfg.FeeRate.Normal = defaults.FeeRate.Normal
		}
		if chainCfg.FeeRate.Fast == 0 {
			chainCfg.FeeRate.Fast = defaults.FeeRate.Fast
		}
		if strings.TrimSpace(chainCfg.FeeRate.Default) == "" {
			chainCfg.FeeRate.Default = defaults.FeeRate.Default
		}
		cfg.Wallet.Chains[chain] = chainCfg
	}
}

func applyWalletChainEnv(cfg *Config, chain string, envName string) {
	value := strings.TrimSpace(os.Getenv(envName))
	if value == "" {
		return
	}
	chainCfg := cfg.Wallet.Chains[chain]
	chainCfg.Enabled = true
	chainCfg.CoreURL = value
	cfg.Wallet.Chains[chain] = chainCfg
}

func applyWalletV11Env(cfg *Config, chain string, prefix string) {
	chainCfg := cfg.Wallet.Chains[chain]
	if value := strings.TrimSpace(os.Getenv(prefix + "_BROADCAST_PATH")); value != "" {
		chainCfg.BroadcastPath = value
	}
	if value := strings.TrimSpace(os.Getenv(prefix + "_FEE_RATE_UNIT")); value != "" {
		chainCfg.FeeRate.Unit = value
	}
	if value := strings.TrimSpace(os.Getenv(prefix + "_FEE_RATE_DEFAULT")); value != "" {
		chainCfg.FeeRate.Default = value
	}
	if value, ok := parsePositiveInt64Env(prefix + "_FEE_RATE_SLOW"); ok {
		chainCfg.FeeRate.Slow = value
	}
	if value, ok := parsePositiveInt64Env(prefix + "_FEE_RATE_NORMAL"); ok {
		chainCfg.FeeRate.Normal = value
	}
	if value, ok := parsePositiveInt64Env(prefix + "_FEE_RATE_FAST"); ok {
		chainCfg.FeeRate.Fast = value
	}
	cfg.Wallet.Chains[chain] = chainCfg
}

func parsePositiveInt64Env(name string) (int64, bool) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, false
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		return 0, false
	}
	return value, true
}
