package imagebuild

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"
)

const (
	reportedLines = 20
	killDelay     = 5 * time.Second
)

// Build builds the image and loads it into Docker as ref. It runs the Docker
// CLI, because BuildKit's client protocol is not part of the Docker API module.
func Build(ctx context.Context, spec Spec, ref string) error {
	docker, err := exec.LookPath("docker")
	if err != nil {
		return fmt.Errorf("building an image needs the Docker CLI with buildx on the machine running Terraform: %w", err)
	}

	var output bytes.Buffer
	cmd := exec.CommandContext(ctx, docker, buildCommand(spec, ref)...)
	cmd.Stdout = &output
	cmd.Stderr = &output
	cmd.WaitDelay = killDelay

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
		return fmt.Errorf("build image %s: %w\n%s", ref, err, lastLines(output.String(), reportedLines))
	}
	return nil
}

func buildCommand(spec Spec, ref string) []string {
	args := []string{"buildx", "build", "--load", "--progress=plain", "--tag", ref, "--file", spec.dockerfilePath()}
	if spec.Target != "" {
		args = append(args, "--target", spec.Target)
	}

	names := make([]string, 0, len(spec.BuildArgs))
	for name := range spec.BuildArgs {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		args = append(args, "--build-arg", name+"="+spec.BuildArgs[name])
	}
	return append(args, "--", spec.SrcPath)
}

func lastLines(output string, count int) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	return strings.Join(lines[max(0, len(lines)-count):], "\n")
}
