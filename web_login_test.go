package main

import (
	"os/exec"
	"testing"
)

func TestWebLoginCompletionBoundaries(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("页面异步测试需要 Node；Go 后端回归仍独立执行")
	}
	output, err := exec.Command(node, "--test", "tests/login-flow.test.cjs").CombinedOutput()
	if err != nil {
		t.Fatalf("页面登录完成/取消回归失败：%v\n%s", err, output)
	}
}
