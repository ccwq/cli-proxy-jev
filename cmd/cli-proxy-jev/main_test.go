package main

import (
	"io"
	"reflect"
	"testing"
)

// 给定：--config/-c 出现一次、两次、混用或超过两次。
// 当：解析命令行参数。
// 那么：按命令行给出的顺序收集配置路径，最多接受两份。
func TestConfigFlagRepeatableAndOrdered(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want []string
	}{
		{"short once", []string{"-c", "a.yaml"}, []string{"a.yaml"}},
		{"long once", []string{"--config", "a.yaml"}, []string{"a.yaml"}},
		{"short twice", []string{"-c", "a.yaml", "-c", "b.yaml"}, []string{"a.yaml", "b.yaml"}},
		{"long twice", []string{"--config", "a.yaml", "--config", "b.yaml"}, []string{"a.yaml", "b.yaml"}},
		{"mixed", []string{"-c", "a.yaml", "--config", "b.yaml"}, []string{"a.yaml", "b.yaml"}},
		{"mixed reversed", []string{"--config", "a.yaml", "-c", "b.yaml"}, []string{"a.yaml", "b.yaml"}},
		{"equals form", []string{"--config=a.yaml", "-c", "b.yaml"}, []string{"a.yaml", "b.yaml"}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			paths, _, err := parseFlags(io.Discard, tt.args)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual([]string(paths), tt.want) {
				t.Fatalf("paths = %v, want %v", paths, tt.want)
			}
		})
	}
}

// 给定：配置路径缺失、为空、超过两份，或第二份没有配置选项。
// 当：解析命令行参数。
// 那么：一律报错，不启动服务。
func TestConfigFlagLimits(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"missing", []string{}},
		{"missing with host", []string{"--host", "127.0.0.1"}},
		{"empty short", []string{"-c", ""}},
		{"empty long", []string{"--config="}},
		{"blank short", []string{"-c", "   "}},
		{"three files", []string{"-c", "a.yaml", "-c", "b.yaml", "-c", "c.yaml"}},
		{"second path without flag", []string{"-c", "a.yaml", "b.yaml"}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, err := parseFlags(io.Discard, tt.args); err == nil {
				t.Fatal("expected the command line to be rejected")
			}
		})
	}
}

// 给定：命令行显式给出监听地址或没有给出。
// 当：解析命令行参数。
// 那么：给出时返回覆盖值，没有时返回空覆盖。
func TestHostOverrideFlag(t *testing.T) {
	for _, args := range [][]string{{"-c", "a.yaml", "-H", "127.0.0.1"}, {"-c", "a.yaml", "--host", "127.0.0.1"}} {
		_, host, err := parseFlags(io.Discard, args)
		if err != nil || host == nil || *host != "127.0.0.1" {
			t.Fatalf("host override = %v, error = %v", host, err)
		}
	}
	_, host, err := parseFlags(io.Discard, []string{"-c", "a.yaml"})
	if err != nil || host != nil {
		t.Fatalf("host override = %v, error = %v", host, err)
	}
}
