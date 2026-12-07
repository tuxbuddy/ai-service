// Package resp 统一 JSON 响应信封（模板自管）。
// 错误路径底层为 oekit BizError；可用 Fail 走 mw.Fail 出口。
package resp

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	mw "github.com/oekit/middleware"
	ektErrors "github.com/oekit/pkg/errors"

	"github.com/tuxbuddy/tuxai-service/internal/pkg/errors"
)

type Response struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

type PageData struct {
	List     interface{} `json:"list"`
	Total    int64       `json:"total"`
	Page     int         `json:"page"`
	PageSize int         `json:"page_size"`
}

func Success(c *app.RequestContext, data interface{}) {
	c.JSON(consts.StatusOK, Response{
		Code:    errors.CodeSuccess,
		Message: errors.GetMessage(errors.CodeSuccess),
		Data:    data,
	})
}

func SuccessWithMessage(c *app.RequestContext, message string, data interface{}) {
	c.JSON(consts.StatusOK, Response{
		Code:    errors.CodeSuccess,
		Message: message,
		Data:    data,
	})
}

// failBiz 写出 BizError：HTTP 用 HTTPCode（0 则按业务码映射）。
func failBiz(c *app.RequestContext, err *ektErrors.BizError) {
	status := err.HTTPCode
	if status == 0 {
		status = errors.HTTPStatusOf(err.BizCode)
	}
	c.JSON(status, Response{
		Code:    err.BizCode,
		Message: err.Message,
	})
}

// Fail 走 oekit mw.Fail（推荐 handler 使用）。
func Fail(ctx context.Context, c *app.RequestContext, err error) {
	mw.Fail(ctx, c, err)
}

// Error 按业务码输出默认文案错误。
func Error(c *app.RequestContext, code int) {
	failBiz(c, errors.New(code, errors.GetMessage(code)))
}

// ErrorWithMessage 自定义文案错误。
func ErrorWithMessage(c *app.RequestContext, code int, message string) {
	failBiz(c, errors.New(code, message))
}

func BadRequest(c *app.RequestContext, message string) {
	failBiz(c, errors.BadRequest(message))
}

func NotFound(c *app.RequestContext, message string) {
	failBiz(c, errors.NotFound(message))
}

func InternalError(c *app.RequestContext, message string) {
	failBiz(c, errors.InternalError(message))
}

func Unauthorized(c *app.RequestContext, message string) {
	failBiz(c, errors.Unauthorized(message))
}

func DBError(c *app.RequestContext, message string) {
	failBiz(c, errors.DBError(message))
}

func Page(c *app.RequestContext, list interface{}, total int64, page, pageSize int) {
	Success(c, PageData{
		List:     list,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
	})
}
