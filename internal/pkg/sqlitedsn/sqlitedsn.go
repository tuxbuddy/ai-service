// Package sqlitedsn 生产 sqlite DSN 与连接池口径单源。
// 主库（repo/db）与 diag 子服务的 TaskStore 共用——此前修复漂移：
// SQLITE_BUSY 修复（immediate 事务锁 + 池 8）只落到主库，diag 侧仍是
// 无 immediate、池 1 全串行化的老参数，同一缺陷两种命运。
package sqlitedsn

import "strings"

// MaxOpenConns 是 sqlite 连接池上限。WAL 模式下读写可并发（写仍单写者，
// 由 busy_timeout 排队）；此前固定 1 会把所有请求串行化。
const MaxOpenConns = 8

// DSN 为裸路径 DSN 补上 file: 前缀与性能/稳健性 pragma：
//   - journal_mode(WAL)：默认 rollback journal 下读写互斥，WAL 允许读写并发；
//   - busy_timeout(5000)：默认遇到锁立即报 SQLITE_BUSY，并发写会随机失败；
//   - synchronous(NORMAL)：WAL 下的推荐档位，兼顾持久性与写入吞吐；
//   - _txlock=immediate：事务开启即取写锁——deferred 事务"先 SELECT 后 INSERT"
//     会先拿读快照再升级写锁，别处一旦已提交即 SQLITE_BUSY_SNAPSHOT，
//     busy_timeout 对该错误无效；immediate 让并发写排队而不是打死。
//
// 已含 query 参数或 file: 前缀的 DSN 视为调用方显式配置，原样透传。
func DSN(path string) string {
	if path == "" || strings.HasPrefix(path, "file:") || strings.Contains(path, "?") {
		return path
	}
	return "file:" + path +
		"?_pragma=journal_mode(WAL)" +
		"&_pragma=busy_timeout(5000)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_txlock=immediate"
}
