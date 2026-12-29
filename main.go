package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type Config struct {
	Targets []Target `json:"targets"`
}

type Target struct {
	Name    string   `json:"name"`
	Inputs  []string `json:"inputs"`
	Output  string   `json:"output"`
	Command []string `json:"command"`
}

type fingerprintInput struct {
	Path     string `json:"path"`
	Contents []byte `json:"contents"`
}

type fingerprintData struct {
	Inputs           []fingerprintInput `json:"inputs"`
	Command          []string           `json:"command"`
	CompilerChecksum string             `json:"compiler_checksum,omitempty"`
	TargetPlatform   string             `json:"target_platform,omitempty"`
}

type BuildRecord struct {
	InputFingerprint string `json:"input_fingerprint"`
	OutputChecksum   string `json:"output_checksum"`
}

type TargetResult struct {
	Outcome string // skipped, restored, or built
	Record  BuildRecord
}

type completedTarget struct {
	target Target
	result TargetResult
	err    error
}

func loadconfig(tgt_name string, jobs int) error {
	data, err := os.ReadFile("buildtool.json")
	if err != nil {
		return fmt.Errorf("couldn't read buildtool.json due to: %w", err)
	}

	var configstruct Config

	if err := json.Unmarshal(data, &configstruct); err != nil {
		return fmt.Errorf("couldn't unpack json: %w", err)
	}

	byOutput := make(map[string]Target)

	for _, target := range configstruct.Targets {
		byOutput[target.Output] = target
	}

	index := slices.IndexFunc(configstruct.Targets, func(target Target) bool {
		return target.Name == tgt_name
	})

	if index == -1 {
		return fmt.Errorf("target %q not found", tgt_name)
	}

	target := configstruct.Targets[index]
	states := make(map[string]int)
	var order []Target
	var visited []Target
	if err := collectBuildOrder(target, byOutput, states, &order, visited); err != nil {
		return err
	}
	if err := os.MkdirAll("build", 0755); err != nil {
		return fmt.Errorf("couldn't create build directory: %w", err)
	}

	lockFile, err := os.OpenFile(".buildtool.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open workspace lock: %w", err)
	}
	defer lockFile.Close()

	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock workspace: %w", err)
	}

	if err := cleanBuildTemps("build"); err != nil {
		return err
	}

	fpdata, err := os.ReadFile("build/.fingerprints.json")
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("trouble opening build/.fingerprints.json: %w", err)
	}

	fpmap := make(map[string]BuildRecord)
	if err == nil {
		if err := json.Unmarshal(fpdata, &fpmap); err != nil {
			return fmt.Errorf("couldn't unpack build/.fingerprints.json: %w", err)
		}
	}

	//aws set up
	bucket := os.Getenv("S3_BUCKET")
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-2"
	}

	var client *s3.Client
	ctx := context.Background()
	if bucket != "" {
		cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
		if err != nil {
			log.Printf("load AWS config: %v", err)
		} else {
			client = s3.NewFromConfig(cfg)
		}
	}

	remaining, dependents := buildDependencies(order, byOutput)
	for key, value := range remaining {
		fmt.Printf("%s: %d\n", key, value)
	}
	for key, value := range dependents {
		print(key, " -> ")
		for _, target := range value {
			print(target.Name)
		}
		print("\n")
	}

	var ready []Target
	for _, target := range order {
		if remaining[target.Output] == 0 {
			ready = append(ready, target)
		}
	}

	completed := make(chan completedTarget)
	running := 0

	// If the scheduler returns early, wait for workers before releasing the lock.
	defer func() {
		for running > 0 {
			<-completed
			running--
		}
	}()

	for len(ready) > 0 || running > 0 {
		for len(ready) > 0 && running < jobs {
			target := ready[0]
			ready = ready[1:]
			record := fpmap[target.Output]

			running++
			go func(target Target, record BuildRecord) {
				result, err := buildTarget(ctx, client, bucket, target, record)
				completed <- completedTarget{target: target, result: result, err: err}
			}(target, record)
		}

		finished := <-completed
		running--
		if finished.err != nil {
			return finished.err
		}

		target, targetresult := finished.target, finished.result

		if targetresult.Outcome != "skipped" {
			fpmap[target.Output] = targetresult.Record
			value, err := json.Marshal(fpmap)
			if err != nil {
				return fmt.Errorf("couldn't convert to Json: %w", err)
			}
			if err := saveFingerprints(value); err != nil {
				return err
			}

			//aws upload
			if client != nil && targetresult.Outcome == "built" {
				if err := uploadToS3(ctx, client, bucket, targetresult.Record.InputFingerprint, target.Output, targetresult.Record.OutputChecksum); err != nil {
					log.Print(err)
				}
			}
		}

		for _, dependent := range dependents[target.Output] {
			remaining[dependent.Output]--
			if remaining[dependent.Output] == 0 {
				ready = append(ready, dependent)
			}
		}
	}
	return nil
}

func collectBuildOrder(target Target, byOutput map[string]Target,
	states map[string]int, order *[]Target, visited []Target) error {
	//0 is unvisted, 1 is visiting, 2 is finished
	state := states[target.Output]
	visited = append(visited, target)
	if state == 2 {
		return nil
	} else if state == 1 {
		start := slices.IndexFunc(visited, func(step Target) bool {
			return step.Output == target.Output
		})

		var names []string
		for _, step := range visited[start:] {
			names = append(names, step.Name)
		}
		return fmt.Errorf("cycle found: %s", strings.Join(names, " -> "))
	}

	states[target.Output] = 1
	for _, input := range target.Inputs {
		producer, ok := byOutput[input]
		if ok {
			if err := collectBuildOrder(producer, byOutput, states, order, visited); err != nil {
				return err
			}
		}
	}
	states[target.Output] = 2
	*order = append(*order, target)
	return nil
}

func saveFingerprints(value []byte) error {
	tmp, err := os.CreateTemp("build", ".fingerprints-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary fingerprint file: %w", err)
	}

	path := tmp.Name()
	defer os.Remove(path)

	if _, err := tmp.Write(value); err != nil {
		tmp.Close()
		return fmt.Errorf("write temporary fingerprint file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary fingerprint file: %w", err)
	}
	if err := os.Rename(path, "build/.fingerprints.json"); err != nil {
		return fmt.Errorf("replace fingerprint file: %w", err)
	}
	return nil
}

func targetFingerprint(target Target) (string, error) {
	payload := fingerprintData{Command: target.Command}
	for _, input := range target.Inputs {
		data, err := os.ReadFile(input)
		if err != nil {
			return "", fmt.Errorf("couldn't read %q: %w", input, err)
		}
		payload.Inputs = append(payload.Inputs, fingerprintInput{Path: input, Contents: data})
	}

	if len(target.Command) > 0 && target.Command[0] == "gcc" {
		gccPath, err := exec.LookPath("gcc")
		if err != nil {
			return "", fmt.Errorf("find GCC: %w", err)
		}

		compilerChecksum, err := fileChecksum(gccPath)
		if err != nil {
			return "", fmt.Errorf("hash GCC: %w", err)
		}

		output, err := exec.Command(gccPath, "-dumpmachine").Output()
		if err != nil {
			return "", fmt.Errorf("get GCC target platform: %w", err)
		}
		targetPlatform := strings.TrimSpace(string(output))
		payload.CompilerChecksum, payload.TargetPlatform = compilerChecksum, targetPlatform

	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("couldn't encode fingerprint data: %w", err)
	}

	sum := sha256.Sum256(encoded)
	return fmt.Sprintf("%x", sum), nil
}

func runTarget(target Target) error {
	idx := slices.Index(target.Command[1:], "{output}")
	if idx == -1 {
		return fmt.Errorf("No {output} found in command for %q", target.Name)
	}
	idx += 1
	if slices.Index(target.Command[idx+1:], "{output}") != -1 {
		return fmt.Errorf("target %q has more than one {output}", target.Name)
	}

	tmpDir, err := os.MkdirTemp(filepath.Dir(target.Output), ".output-*")
	if err != nil {
		return fmt.Errorf("create temporary %q output file: %w", target.Name, err)
	}
	path := filepath.Join(tmpDir, filepath.Base(target.Output))
	defer os.RemoveAll(tmpDir)

	cmdslice := slices.Clone(target.Command)
	cmdslice[idx] = path

	fmt.Println(target.Command)
	cmd := exec.Command(cmdslice[0], cmdslice[1:]...)
	cmd.Stderr = os.Stderr
	cmd.Stdout = os.Stdout
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("target %q failed:%w", target.Name, err)
	}

	if os.Getenv("BUILDTOOL_TEST_INTERRUPT") == "before-output-rename" {
		os.Exit(86)
	}

	//pause for external kill recovery
	if marker := os.Getenv("BUILDTOOL_TEST_PAUSE_FILE"); marker != "" {
		if err := os.WriteFile(marker, []byte("ready\n"), 0600); err != nil {
			return fmt.Errorf("write pause marker: %w", err)
		}
		for {
			time.Sleep(time.Second)
		}
	}

	if err := os.Rename(path, target.Output); err != nil {
		return fmt.Errorf("replace %q output file: %w", target.Name, err)
	}
	return nil
}

func fileChecksum(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("couldn't read %q: %w", path, err)
	}

	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum), nil
}
func cleanBuildTemps(path string) error {
	contents, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, entry := range contents {
		name := entry.Name()
		if strings.HasPrefix(name, ".output-") {
			if err := os.RemoveAll(filepath.Join(path, name)); err != nil {
				return err
			}
		} else if entry.Type().IsRegular() && strings.HasPrefix(name, ".fingerprints-") &&
			strings.HasSuffix(name, ".tmp") {
			if err := os.Remove(filepath.Join(path, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

func buildTarget(
	ctx context.Context,
	client *s3.Client,
	bucket string,
	target Target,
	record BuildRecord,
) (TargetResult, error) {
	targetresult := TargetResult{}
	useS3 := client != nil
	if len(target.Command) == 0 {
		return targetresult, fmt.Errorf("target %q has no command", target.Name)
	}

	fingerprint, err := targetFingerprint(target)
	if err != nil {
		return targetresult, fmt.Errorf("couldn't fingerprint target %q: %w", target.Name, err)
	}

	fmt.Printf("%s fingerprint: %s\n", target.Name, fingerprint)

	if record.InputFingerprint == fingerprint {
		checksum, err := fileChecksum(target.Output)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return targetresult, fmt.Errorf("check output %q: %w", target.Output, err)
		}
		if err == nil && checksum == record.OutputChecksum {
			fmt.Printf("skipping %s: up to date\n", target.Name)
			targetresult.Outcome = "skipped"
			targetresult.Record = record
			return targetresult, nil
		}
	}

	restored := false
	var newchecksum string
	//aws cache look up
	if useS3 {
		newchecksum, restored, err = restoreFromS3(ctx, client, bucket, fingerprint, target.Output)
		if err != nil {
			log.Print(err)
		}
		if restored {
			fmt.Printf("skipping %s: matching file found in s3\n", target.Output)
			return TargetResult{
				Outcome: "restored",
				Record: BuildRecord{
					InputFingerprint: fingerprint,
					OutputChecksum:   newchecksum,
				}}, nil
		}
	}

	if err := runTarget(target); err != nil {
		return targetresult, err
	}

	if os.Getenv("BUILDTOOL_TEST_INTERRUPT") == "before-build-record-save" {
		os.Exit(86)
	}
	newchecksum, err = fileChecksum(target.Output)
	if err != nil {
		return targetresult, fmt.Errorf("%q: %w", target.Name, err)
	}

	targetresult.Outcome = "built"
	targetresult.Record = BuildRecord{InputFingerprint: fingerprint,
		OutputChecksum: newchecksum}

	return targetresult, nil
}

func buildDependencies(order []Target, byOutput map[string]Target) (map[string]int, map[string][]Target) {
	remaining := make(map[string]int)
	dependents := make(map[string][]Target)

	for _, target := range order {
		remaining[target.Output] = 0
		seen := make(map[string]bool)

		for _, input := range target.Inputs {
			if producer, ok := byOutput[input]; ok && !seen[producer.Output] {
				seen[producer.Output] = true
				remaining[target.Output]++
				dependents[producer.Output] = append(dependents[producer.Output], target)
			}
		}
	}

	return remaining, dependents
}

func main() {
	if (len(os.Args) != 3 && len(os.Args) != 5) || os.Args[1] != "build" {
		fmt.Fprintln(os.Stderr, "wrong usage\nuse 'go run . build <target_name>'")
		os.Exit(1)
	}

	jobs := 1
	targetName := os.Args[2]

	if len(os.Args) == 5 {
		var err error
		jobs, err = strconv.Atoi(os.Args[3])
		if os.Args[2] != "-j" || err != nil || jobs < 1 {
			fmt.Fprintln(os.Stderr, "usage: go run . build [-j <jobs>] <target_name>")
			os.Exit(1)
		}
		targetName = os.Args[4]
	}

	if err := loadconfig(targetName, jobs); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

}
