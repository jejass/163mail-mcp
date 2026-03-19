package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

func initializeResult() map[string]any {
	return map[string]any{
		"protocolVersion": "2024-11-05",
		"serverInfo": map[string]any{
			"name":    "163mail-mcp",
			"version": "0.1.0",
		},
		"capabilities": map[string]any{
			"tools": map[string]any{},
		},
	}
}

func toolsListResult() map[string]any {
	return map[string]any{
		"tools": []map[string]any{
			{
				"name":        "login",
				"description": "打开 163 邮箱登录页，用户在浏览器中手动登录。",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				},
			},
			{
				"name":        "check_login_status",
				"description": "检查当前浏览器页面是否已经登录 163 邮箱。",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				},
			},
			{
				"name":        "send_mail",
				"description": "发送邮件。参数包含收件人、主题和内容。",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"to": map[string]any{
							"type":        "string",
							"description": "收件人邮箱，支持多人，多个邮箱用分号分隔。",
						},
						"subject": map[string]any{
							"type":        "string",
							"description": "邮件主题，不能为空。",
						},
						"content": map[string]any{
							"type":        "string",
							"description": "邮件正文，不能为空。",
						},
					},
					"required": []string{"to", "subject", "content"},
				},
			},
			{
				"name":        "send_mail_with_big_attachment",
				"description": "发送带本地大附件的邮件。支持最多 5 个附件，每个附件不超过 500MB。",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"to": map[string]any{
							"type":        "string",
							"description": "收件人邮箱，支持多人，多个邮箱用分号分隔。",
						},
						"subject": map[string]any{
							"type":        "string",
							"description": "邮件主题，不能为空。",
						},
						"content": map[string]any{
							"type":        "string",
							"description": "邮件正文，不能为空。",
						},
						"attachment_paths": map[string]any{
							"type":        "array",
							"description": "本地附件绝对路径列表，最多 5 个文件，每个文件不超过 500MB。",
							"items": map[string]any{
								"type": "string",
							},
							"minItems": 1,
							"maxItems": 5,
						},
					},
					"required": []string{"to", "subject", "content", "attachment_paths"},
				},
			},
		},
	}
}

func (s *MCPServer) handleToolCall(r *http.Request, rawParams json.RawMessage) (any, *JSONRPCError) {
	var params ToolCallParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, &JSONRPCError{Code: -32602, Message: fmt.Sprintf("invalid tool params: %v", err)}
	}

	ctx, cancel := context.WithTimeout(r.Context(), toolCallTimeout(params.Name))
	defer cancel()

	switch params.Name {
	case "login":
		msg, err := s.service.Login(ctx)
		if err != nil {
			return toolErrorResult(err), nil
		}
		return toolTextResult(msg), nil
	case "check_login_status":
		status, err := s.service.CheckLoginStatus(ctx)
		if err != nil {
			return toolErrorResult(err), nil
		}
		return map[string]any{
			"content": []map[string]any{
				{
					"type": "text",
					"text": status.Message,
				},
			},
			"structuredContent": status,
			"isError":           false,
		}, nil
	case "send_mail":
		var input SendMailInput
		if err := decodeToolArguments(params.Arguments, &input); err != nil {
			return toolErrorResult(err), nil
		}
		msg, err := s.service.SendMail(ctx, input)
		if err != nil {
			return toolErrorResult(err), nil
		}
		return toolTextResult(msg), nil
	case "send_mail_with_big_attachment":
		var input SendMailWithBigAttachmentInput
		if err := decodeToolArguments(params.Arguments, &input); err != nil {
			return toolErrorResult(err), nil
		}
		msg, err := s.service.SendMailWithBigAttachment(ctx, input)
		if err != nil {
			return toolErrorResult(err), nil
		}
		return toolTextResult(msg), nil
	default:
		return nil, &JSONRPCError{Code: -32602, Message: fmt.Sprintf("unknown tool: %s", params.Name)}
	}
}

func toolCallTimeout(name string) time.Duration {
	switch name {
	case "send_mail_with_big_attachment":
		return 45 * time.Minute
	default:
		return 90 * time.Second
	}
}

func decodeToolArguments(raw json.RawMessage, out any) error {
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode tool arguments: %w", err)
	}
	return nil
}

func toolTextResult(message string) map[string]any {
	return map[string]any{
		"content": []map[string]any{
			{
				"type": "text",
				"text": message,
			},
		},
		"isError": false,
	}
}

func toolErrorResult(err error) map[string]any {
	return map[string]any{
		"content": []map[string]any{
			{
				"type": "text",
				"text": err.Error(),
			},
		},
		"isError": true,
	}
}
