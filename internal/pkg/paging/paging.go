// Package paging 提供分页参数归一化。
package paging

// Normalize 归一化 page / pageSize：page 最小 1，pageSize 缺省 defaultSize 且不超过 maxSize。
func Normalize(page, pageSize, defaultSize, maxSize int) (int, int) {
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = defaultSize
	}
	if pageSize > maxSize {
		pageSize = maxSize
	}
	return page, pageSize
}
