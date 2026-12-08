package manage

// Config manage-service 执行后端配置。由 internal/config 解析（含 ${VAR} 环境变量
// 展开与默认值填充）后传入 NewExecutor。放在 manage 包以避免反向依赖 config。
type Config struct {
	// BaseURL manage-service 根地址（如 http://127.0.0.1:18080）。
	BaseURL string `yaml:"base_url"`
	// Token 调用 manage-service 的 Bearer JWT（manage-service 签发的用户令牌，
	// 需为超管或目标项目管理员）。支持 ${VAR} 展开。
	Token string `yaml:"token"`
	// TimeoutSeconds 任务级超时（发布+轮询总预算），上限 1800s。
	TimeoutSeconds int `yaml:"timeout_seconds"`
	// ProjectID ops 任务归属项目；0 表示从首个解析到的 agent 取其所属项目
	// （要求 token 为超管，否则跨项目 agent 会被 manage-service 拒绝）。
	ProjectID uint64 `yaml:"project_id"`
	// ArtifactID 预上传的通用 runner 制品 ID；留空则首次执行时惰性上传并缓存。
	ArtifactID uint64 `yaml:"artifact_id"`
	// WrapperFormat runner 制品形态：
	//   "tar_gz"（默认）= tar.gz 内含 run.sh —— 兼容 legacy TCP 通道 agent
	//     （manage-service 经 TCP 帧 + mTLS 下发后，agent 解包执行 `sh run.sh $1`，
	//      与上游 ai→旧系统 TMS 语义一致）；
	//   "raw" = 单文件脚本 —— 适用于 control_plane HTTP 模式 agent
	//     （下载后以 bash 解释执行）。
	WrapperFormat string `yaml:"wrapper_format"`
}
