package setting

import "strings"

// StopOnSensitiveEnabled 如果检测到敏感词，是否立刻停止生成，否则替换敏感词
var StopOnSensitiveEnabled = true

// StreamCacheQueueLength 流模式缓存队列长度，0表示无缓存
var StreamCacheQueueLength = 0

// DefaultSensitiveWords provides the built-in list when no persisted option exists.
func DefaultSensitiveWords() string {
	return strings.Join([]string{
		"test_sensitive"}, "\n")
}
