package tms

// Config TMS 后端配置。由 internal/config 解析（含 ${VAR} 环境变量展开与默认值填充）后
// 传入 NewExecutor。放在 tms 包以避免 tms 反向依赖 config（config 已依赖 ansible）。
type Config struct {
	BaseURL        string `yaml:"base_url"`
	UserID         string `yaml:"user_id"`
	TimeoutSeconds int    `yaml:"timeout_seconds"`
	// ArtifactMD5X86 预上传的通用 run.sh 制品 md5；留空则首次执行时惰性上传并缓存。
	ArtifactMD5X86 string `yaml:"artifact_md5_x86"`
	// ArtifactMD5Arm 预留（通用 run.sh 为 bash 脚本，架构无关；留作未来二进制制品扩展）。
	ArtifactMD5Arm string `yaml:"artifact_md5_arm"`
}
