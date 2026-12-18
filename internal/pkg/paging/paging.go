// Package paging 提供分页参数归一化。
package paging

import "github.com/oekit/pkg/pagination"

// Normalize 归一化 page / pageSize：page 最小 1，pageSize 缺省 defaultSize 且不超过 maxSize。
func Normalize(page, pageSize, defaultSize, maxSize int) (int, int) {
	return pagination.Policy{DefaultPageSize: defaultSize, MaxPageSize: maxSize}.Normalize(page, pageSize)
}
