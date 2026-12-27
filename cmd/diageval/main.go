// diageval：标准故障集与根因命中率评测 CLI（ai-service #9）。
//
//	fake 模式（默认，CI）：脚本化结论回放管线，确定性结果；
//	llm 模式（手动）：模型可见注入描述等提示。blind 模式仅展示匿名观测。
//
// 用法示例：
//
//	go run ./cmd/diageval -mode=fake -out eval-report.json -md eval-report.md
//	go run ./cmd/diageval -mode=fake -coverage-out logs/eval-coverage.json -coverage-md docs/eval-coverage.md
//	# 由运行环境注入 DIAGEVAL_LLM_API_KEY
//	go run ./cmd/diageval -mode=blind -llm-base-url http://127.0.0.1:18090/v1 -llm-model m
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/tuxbuddy/ai-service/internal/diag/eval"
)

func main() {
	mode := flag.String("mode", eval.ModeFake, "评测模式：fake（脚本化结论，CI 确定性）| llm（有提示）| blind（只给匿名观测）")
	corpusDir := flag.String("corpus", "", "外部故障集目录（缺省用内嵌 corpus/）")
	out := flag.String("out", "", "JSON 评测产物输出路径（缺省只打 stdout 摘要）")
	md := flag.String("md", "", "Markdown 评测产物输出路径")
	coverageOut := flag.String("coverage-out", "", "覆盖矩阵 JSON 输出路径（每类 × 回放/模型/故障/端到端，issue #20）")
	drillPath := flag.String("coverage-drills", "", "本地真实故障和端到端演练的 JSON 清单")
	addReplay := flag.Bool("coverage-replay", false, "在模型评测矩阵中同时运行同一批夹具的脚本回放")
	coverageMd := flag.String("coverage-md", "", "覆盖矩阵 Markdown 输出路径（人读，未跑的层标 not_run+原因）")
	llmBaseURL := flag.String("llm-base-url", "", "llm 与 blind 模式的OpenAI 兼容 base_url")
	llmModel := flag.String("llm-model", "", "llm 与 blind 模式的模型名")
	llmTimeout := flag.Duration("llm-timeout", 120*time.Second, "llm 与 blind 模式的单次调用超时")
	flag.Parse()

	var cases []eval.FaultCase
	var err error
	if dir := *corpusDir; dir != "" {
		cases, err = eval.LoadCorpusDir(dir)
	} else {
		cases, err = eval.LoadCorpus()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "加载故障集失败: %v\n", err)
		os.Exit(2)
	}

	if (*drillPath != "" || *addReplay) && *coverageOut == "" && *coverageMd == "" {
		fmt.Fprintln(os.Stderr, "请为演练或附加回放指定 -coverage-out 或 -coverage-md")
		os.Exit(2)
	}
	var drills *eval.DrillSet
	if *drillPath != "" {
		drills, err = eval.LoadDrills(*drillPath, cases)
		if err != nil {
			fmt.Fprintf(os.Stderr, "加载演练失败 %v\n", err)
			os.Exit(2)
		}
	}

	cfg := eval.Config{Mode: *mode}
	if *mode == eval.ModeLLM || *mode == eval.ModeBlind {
		key := os.Getenv("DIAGEVAL_LLM_API_KEY")
		if key == "" && *mode == eval.ModeLLM {
			key = os.Getenv("OPENAI_API_KEY")
		}
		cfg.LLM = &eval.LLMOptions{
			BaseURL:    *llmBaseURL,
			APIKey:     key,
			Model:      *llmModel,
			TimeoutSec: int(llmTimeout.Seconds()),
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	report, err := eval.Run(ctx, cases, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "评测失败: %v\n", err)
		os.Exit(2)
	}

	// 产物留档（issue #9 判据：报告留档、结果可对比）。
	if *out != "" {
		raw, jerr := report.JSON()
		if jerr != nil {
			fmt.Fprintf(os.Stderr, "JSON 产物序列化失败: %v\n", jerr)
			os.Exit(2)
		}
		if werr := os.WriteFile(*out, append(raw, '\n'), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "写入 %s 失败: %v\n", *out, werr)
			os.Exit(2)
		}
	}
	if *md != "" {
		if werr := os.WriteFile(*md, []byte(report.Markdown()), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "写入 %s 失败: %v\n", *md, werr)
			os.Exit(2)
		}
	}

	// 各层独立取证，附加的脚本回放无需模型配置。
	if *coverageOut != "" || *coverageMd != "" {
		var replay, live *eval.Report
		if report.Mode == eval.ModeFake {
			replay = report
		} else {
			live = report
			if *addReplay {
				replay, err = eval.Run(ctx, cases, eval.Config{Mode: eval.ModeFake})
				if err != nil {
					fmt.Fprintf(os.Stderr, "附加回放失败 %v\n", err)
					os.Exit(2)
				}
			}
		}
		matrix := eval.BuildCoverage(cases, replay, live, drills)
		if verr := matrix.Validate(); verr != nil {
			fmt.Fprintf(os.Stderr, "覆盖矩阵自洽校验失败: %v\n", verr)
			os.Exit(2)
		}
		if *coverageOut != "" {
			raw, cerr := matrix.JSON()
			if cerr != nil {
				fmt.Fprintf(os.Stderr, "覆盖矩阵 JSON 序列化失败: %v\n", cerr)
				os.Exit(2)
			}
			if werr := os.WriteFile(*coverageOut, append(raw, '\n'), 0o644); werr != nil {
				fmt.Fprintf(os.Stderr, "写入 %s 失败: %v\n", *coverageOut, werr)
				os.Exit(2)
			}
		}
		if *coverageMd != "" {
			if werr := os.WriteFile(*coverageMd, []byte(matrix.Markdown()), 0o644); werr != nil {
				fmt.Fprintf(os.Stderr, "写入 %s 失败: %v\n", *coverageMd, werr)
				os.Exit(2)
			}
		}
	}

	// stdout 摘要（人读；完整产物走 -out/-md）。
	fmt.Printf("故障集 %d 条 | 模式 %s | 通过 %d (%.0f%%) | 根因命中率 %.0f%% | 证据召回 %.2f | 可追溯率 %.0f%%\n",
		report.CorpusSize, report.Mode, report.Passed, report.PassRate*100,
		report.RootCauseHitRate*100, report.MeanEvidenceRecall, report.TraceabilityRate*100)
	if report.Mode != eval.ModeFake {
		fmt.Printf("错误归因 %d | 自称已验证 %d | 合理拒答 %d | 合理存疑 %d | 有证据支持的正向命中 %d/%d | 执行错误 %d\n",
			report.IncorrectAttributions, report.UnsupportedVerifications, report.ReasonableRefusals, report.ReasonableUncertain,
			report.ReferenceSupported, report.PositiveCases, report.ExecutionErrors)
	}
	for _, c := range report.Cases {
		if !c.Pass {
			status := "FAIL"
			if c.Err != "" {
				status = "ERROR"
			}
			fmt.Printf("  [%s] %s: %s\n", status, c.ID, failReason(c))
		}
	}

	// fake 模式 = CI 门禁：任何用例不通过则退出码 1（模型模式仅报告，
	// 基线数字随评审定，不在 CLI 里做门禁）。
	if report.Mode == eval.ModeFake && report.Passed != report.CorpusSize {
		os.Exit(1)
	}
	// 无产物输出路径时也给出 Markdown 去向提示（避免“跑了但没留档”）。
	if *out == "" && *md == "" {
		fmt.Println("提示: 用 -out report.json -md report.md 留档评测产物")
	}
}

func failReason(c eval.CaseResult) string {
	if c.Err != "" {
		return c.Err
	}
	if len(c.FailReasons) > 0 {
		return fmt.Sprint(c.FailReasons)
	}
	return errors.New("未通过").Error()
}
