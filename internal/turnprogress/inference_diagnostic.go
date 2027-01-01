package turnprogress

import (
	"fmt"
	"time"

	"flashclaw/internal/model"
)

func describeInferenceFailure(d model.InferenceDiagnostic) string {
	http := "未收到 HTTP 响应"
	if d.Status != 0 {
		http = fmt.Sprintf("已收到 HTTP %d", d.Status)
	}
	if d.Stage == model.InferenceRequest {
		switch d.Problem {
		case model.InferenceNotBuilt:
			return "FlashClaw 未能构造模型请求，未发送。"
		case model.InferenceTimeout:
			return "模型请求超时；" + http + inferenceElapsed(d) + "。具体原因尚未确定。"
		case model.InferenceDNS:
			return http + "：域名解析失败。"
		case model.InferenceReadInterrupted:
			return http + "：请求阶段连接中断，具体原因尚未确定。"
		default:
			return http + "：请求阶段失败，具体原因尚未确定。"
		}
	}
	if d.Stage == model.InferenceHTTP {
		return http + "，不是模型推理预期的 HTTP 状态。"
	}

	terminal := d.Terminal()
	var observation string
	switch {
	case terminal != "":
		observation = "已收到结束标记（" + terminal + "）"
	case d.Stage == model.InferenceStream && d.ReceivedBody:
		observation = "已收到流式数据，但未收到结束标记"
	case d.Stage == model.InferenceStream:
		observation = "未收到流式数据"
	case d.Stage == model.InferenceBody && d.ReceivedBody:
		observation = "已收到部分响应正文"
	case d.Stage == model.InferenceBody:
		observation = "未收到响应正文"
	}
	withObservation := func(detail string) string {
		if observation == "" {
			return http + "，但" + detail
		}
		return http + "；" + detail + "（" + observation + "）"
	}
	readStage := "读取响应正文"
	if d.Stage == model.InferenceStream {
		readStage = "读取模型流"
	}
	switch d.Problem {
	case model.InferenceTimeout:
		return withObservation(readStage+"时超时") + inferenceElapsed(d) + "。具体原因尚未确定。"
	case model.InferenceReadInterrupted:
		return withObservation(readStage+"时中断") + "。具体原因尚未确定。"
	case model.InferenceWrongMedia:
		return http + "，但响应不是预期的 SSE 流。"
	case model.InferenceMalformed:
		if d.Stage == model.InferenceStream {
			return http + "，但流式事件格式无效。"
		}
		return http + "，但模型响应格式无效。"
	case model.InferenceEmpty:
		if terminal != "" {
			return http + "；" + observation + "，但没有可用答复。"
		}
		if d.ReceivedBody {
			return http + "，但响应中没有候选结果。"
		}
		return http + "，但响应正文为空。"
	case model.InferenceNoTerminal:
		return http + "；已收到流式数据，但流结束前没有收到结束标记。"
	case model.InferenceExplicitFailure:
		switch terminal {
		case "response.failed":
			return http + "，但模型流报告失败（response.failed）。"
		case "response.incomplete":
			return http + "，但模型流报告未完成（response.incomplete）。"
		case "response.cancelled":
			return http + "，但模型流报告已取消（response.cancelled）。"
		case "finishReason":
			return http + "，但模型流的结束标记（finishReason）未表明成功。"
		default:
			return http + "，但模型流返回了错误事件。"
		}
	case model.InferenceReadLimit:
		return http + "，但模型响应超过 FlashClaw 的读取上限。"
	default:
		if terminal != "" {
			return http + "；" + observation + "，但结果未通过校验。"
		}
		if d.Stage == model.InferenceValidate {
			return http + "，但模型结果未通过校验。"
		}
		if d.Stage == model.InferenceStream {
			return http + "，但未能解析出有效的模型流结果。"
		}
		return http + "，但未得到可用的模型响应。"
	}
}

func inferenceElapsed(d model.InferenceDiagnostic) string {
	if d.Elapsed < time.Second {
		return ""
	}
	return fmt.Sprintf("，请求耗时约 %d 秒", d.Elapsed.Round(time.Second)/time.Second)
}
