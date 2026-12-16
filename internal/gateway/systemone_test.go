package gateway

import "testing"

// 给定：noul 问题中的 instructions 缺失、为空或使用不支持的 JSON 类型。
// 当：网关校验非流式决策请求。
// 那么：拒绝请求，不进入上游转发。
func TestInvalidInstructions(t *testing.T) {
	for _, field := range []string{"", `,"instructions":null`, `,"instructions":" \n"`, `,"instructions":{}`, `,"instructions":[]`, `,"instructions":42`, `,"instructions":true`} {
		payload := `{"model":"jev-latest","state":"fixture","questions":{"doc":{"type":"noul"` + field + `}}}`
		if _, _, ok := readDecision([]byte(payload)); ok {
			t.Errorf("accepted invalid instructions: %s", field)
		}
	}
}
