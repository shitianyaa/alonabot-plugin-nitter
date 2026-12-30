// Package logtext 为 WebUI 列表提供简短的单行摘要，详细字段仍由调用方记录。
package logtext

import (
	"context"
	"strings"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
)

// Group 去掉换行并限制用户配置的名称长度。
func Group(name string) string {
	n := []rune(strings.Join(strings.Fields(name), " "))
	if len(n) > 32 {
		n = append(n[:32], '…')
	}
	return "分组「" + string(n) + "」"
}

type groupKey struct{}

// WithGroup 让共用的媒体、翻译和投递模块也能标注当前分组。
func WithGroup(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, groupKey{}, Group(name))
}

// Prefix 返回订阅分组标签，手动查询没有分组时留空。
func Prefix(ctx context.Context) string {
	name, _ := ctx.Value(groupKey{}).(string)
	return name
}

// Cause 只输出已知的错误类别，避免把请求地址、凭据或会话标识拼入摘要。
func Cause(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	for _, v := range []struct{ match, reason string }{
		{"deadline exceeded", "超时"}, {"timeout", "超时"}, {"context canceled", "已取消"},
		{"connection refused", "连接被拒绝"}, {"no such host", "域名解析失败"},
		{"http 429", "429 限流"}, {"http 403", "403 拒绝访问"}, {"返回 404", "Fx 返回 404，可能是临时故障"}, {"http 404", "404 未找到资源"},
		{"http 500", "500 上游服务异常"}, {"http 502", "502 网关异常"}, {"http 503", "503 服务不可用"}, {"http 504", "504 网关超时"},
		{"需要配置至少一个自建", "未配置自建镜像"}, {"未配置自建", "未配置自建镜像"},
		{"http 5", "上游服务异常"}, {"permission_denied", "权限不足"}, {"failed_precondition", "前置条件不满足"},
		{"database is locked", "数据库繁忙"}, {"sqlite", "数据库异常"}, {"unsupported", "不支持该消息格式"},
	} {
		if strings.Contains(msg, v.match) {
			return "（" + v.reason + "）"
		}
	}
	return ""
}

// Status 将平台投递结果转换为可读摘要。
func Status(status model.DeliveryStatus) string {
	switch status {
	case model.DeliveryAccepted:
		return "投递成功"
	case model.DeliveryPartial:
		return "部分送达"
	case model.DeliveryUnknown:
		return "回执未知，不自动重发"
	case model.DeliveryRejected:
		return "被平台拒绝"
	case model.DeliverySkipped:
		return "已跳过"
	case model.DeliveryPending:
		return "尚未提交"
	default:
		return "投递失败"
	}
}
