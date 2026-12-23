package agent

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestAgentTestHelper(t *testing.T) {
	if os.Getenv("GT_TEST_HELPER") != "1" {
		return
	}
	mode := ""
	arg := ""
	for i, a := range os.Args {
		if a == "--" && i+1 < len(os.Args) {
			mode = os.Args[i+1]
			if i+2 < len(os.Args) {
				arg = os.Args[i+2]
			}
			break
		}
	}
	switch mode {
	case "cat":
		_, _ = io.Copy(os.Stdout, os.Stdin)
	case "print":
		_, _ = io.WriteString(os.Stdout, strings.ReplaceAll(arg, `\n`, "\n"))
	case "sleep":
		time.Sleep(10 * time.Second)
	case "sleep-short":
		time.Sleep(500 * time.Millisecond)
	}
	os.Exit(0)
}

func testCatCmd() (string, []string) {
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`"%s" -test.run=TestAgentTestHelper$ -- cat`, os.Args[0]),
			append(os.Environ(), "GT_TEST_HELPER=1")
	}
	return "cat", nil
}

func testSleepCmd(short bool) (string, map[string]string) {
	if runtime.GOOS == "windows" {
		mode := "sleep"
		if short {
			mode = "sleep-short"
		}
		return fmt.Sprintf(`"%s" -test.run=TestAgentTestHelper$ -- %s`, os.Args[0], mode),
			map[string]string{"GT_TEST_HELPER": "1"}
	}
	if short {
		return "sleep 0.5", nil
	}
	return "sleep 10", nil
}

func testPrintCmd(s string) (string, map[string]string) {
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`"%s" -test.run=TestAgentTestHelper$ -- print %s`, os.Args[0], s),
			map[string]string{"GT_TEST_HELPER": "1"}
	}
	escaped := strings.ReplaceAll(s, `\n`, "\n")
	return fmt.Sprintf("printf '%%s' '%s'", escaped), nil
}
