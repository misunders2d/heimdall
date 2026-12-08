package router

import (
	"context"
	"strings"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/harness"
)

const mcpNotice = "MCP sign-in through Heimdall is available only in private DMs. DM the bot `mcp login mellanni` to sign in. Do not paste OAuth codes elsewhere."
const employeeMCPNotice = "Heimdall uses your verified Slack identity for Mellanni tools."

func (r *Router) mcpControl(ctx context.Context, in *core.Inbound, role core.Role) bool {
	callback := core.MCPCallback(in.Text)
	text := strings.TrimSpace(in.Text)
	if strings.HasPrefix(text, "!pi ") {
		text = strings.TrimSpace(strings.TrimPrefix(text, "!pi "))
	}
	command := strings.TrimPrefix(text, "/")
	isCommand := strings.HasPrefix(command, "mcp ") && (strings.HasPrefix(command, "mcp login ") || command == "mcp logout" || strings.HasPrefix(command, "mcp logout ") || command == "mcp reconnect" || strings.HasPrefix(command, "mcp reconnect "))
	isStatus := command == "mcp status"
	if !callback && !isCommand && !isStatus {
		return false
	}
	if role != core.RoleOwner && !callback {
		in.Text = "[Private native MCP sign-in UI omitted]"
		in.InterfaceReply = employeeMCPNotice
		return false
	}
	if isStatus {
		return false
	}
	eligible := role == core.RoleOwner && in.Private && !in.Ambient && in.Origin == core.OriginLive && (in.Conv.Interface == "telegram" || in.Conv.Interface == "slack")
	if in.Conv.Interface == "slack" {
		eligible = eligible && in.SlackPrivateOwnerVerified
	}
	if callback {
		if in.Ambient {
			return true
		}
		if eligible {
			r.runsMu.Lock()
			runs := make([]*harness.Run, 0, len(r.runs))
			for run := range r.runs {
				runs = append(runs, run)
			}
			r.runsMu.Unlock()
			for _, run := range runs {
				if run.RespondMCP(ctx, in.From, in.Conv, in.Text) {
					return true
				}
			}
		}
		// Callback never persists even if no pending login or sender is ineligible.
		notice := mcpNotice
		if role == core.RoleEmployee {
			notice = employeeMCPNotice
		}
		if iface := r.ifaces[in.Conv.Interface]; iface != nil {
			_ = iface.Send(ctx, core.Outbound{Conv: in.Conv, ReplyTo: in.MsgID, SlackOwnerTag: in.SlackOwnerTag, Text: notice})
		}
		return true
	}
	if eligible {
		if strings.Contains(command, "slack") && (r.opt.OwnerSlack == nil || !r.opt.OwnerSlack.Enabled) {
			in.Text = ""
			in.InterfaceReply = "Owner Slack is disabled."
			return false
		}
		in.MCPControl = true
		in.Text = "!pi /" + command
	} else {
		in.Text = "[Private native MCP sign-in UI omitted]"
		in.InterfaceReply = mcpNotice
	}
	return false
}
