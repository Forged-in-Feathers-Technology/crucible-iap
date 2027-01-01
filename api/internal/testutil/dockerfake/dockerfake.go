// SPDX-License-Identifier: AGPL-3.0-or-later
// Package dockerfake provides a synchronized in-memory Docker engine for tests.
package dockerfake

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"sync"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// Event records lifecycle calls without exposing mutable engine state.
type Event struct {
	Operation, ID, Name string
	Labels              map[string]string
	Force               bool
	Timeout             *int
}
type instance struct {
	name                string
	config              *container.Config
	autoRemove, running bool
	exit                int64
	done                chan struct{}
	ended               bool
}

// Engine implements the runner Docker interface. Configure before using it.
type Engine struct {
	mu          sync.Mutex
	ExitCode    int64
	KeepRunning bool
	StopError   error
	containers  map[string]*instance
	events      []Event
	starts      int
}

func New(exitCode int64) *Engine {
	return &Engine{ExitCode: exitCode, containers: make(map[string]*instance)}
}
func (e *Engine) Events() []Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Event, len(e.events))
	for i, v := range e.events {
		out[i] = v
		out[i].Labels = maps.Clone(v.Labels)
	}
	return out
}
func (e *Engine) Starts() int { e.mu.Lock(); defer e.mu.Unlock(); return e.starts }
func (e *Engine) Seed(name string, labels map[string]string, running bool) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	id := "seed-" + name
	c := &instance{name: name, config: &container.Config{Labels: maps.Clone(labels)}, running: running, done: make(chan struct{})}
	e.containers[id] = c
	if !running {
		e.end(c, 0)
	}
	return id
}
func (e *Engine) find(id string) (*instance, error) {
	if c := e.containers[id]; c != nil {
		return c, nil
	}
	for _, c := range e.containers {
		if c.name == id {
			return c, nil
		}
	}
	return nil, errdefs.ErrNotFound
}
func (e *Engine) end(c *instance, code int64) {
	if !c.ended {
		c.running = false
		c.exit = code
		c.ended = true
		close(c.done)
	}
}
func (e *Engine) Ping(context.Context) (types.Ping, error) { return types.Ping{}, nil }
func (e *Engine) NetworkList(context.Context, network.ListOptions) ([]network.Summary, error) {
	return nil, nil
}
func (e *Engine) ImageInspect(context.Context, string, ...client.ImageInspectOption) (image.InspectResponse, error) {
	return image.InspectResponse{Config: &dockerspec.DockerOCIImageConfig{ImageConfig: ocispec.ImageConfig{Labels: map[string]string{"io.crucible.runner-contract": "5"}}}}, nil
}
func (e *Engine) ImagePull(context.Context, string, image.PullOptions) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(nil)), nil
}
func (e *Engine) ContainerCreate(_ context.Context, cfg *container.Config, host *container.HostConfig, _ *network.NetworkingConfig, _ *ocispec.Platform, name string) (container.CreateResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, err := e.find(name); err == nil {
		return container.CreateResponse{}, errdefs.ErrConflict
	}
	id := fmt.Sprintf("fake-%d", len(e.events)+1)
	copyCfg := *cfg
	copyCfg.Labels = maps.Clone(cfg.Labels)
	e.containers[id] = &instance{name: name, config: &copyCfg, autoRemove: host.AutoRemove, done: make(chan struct{})}
	e.events = append(e.events, Event{Operation: "create", ID: id, Name: name, Labels: maps.Clone(cfg.Labels)})
	return container.CreateResponse{ID: id}, nil
}
func (e *Engine) ContainerInspect(_ context.Context, id string) (container.InspectResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, err := e.find(id)
	if err != nil {
		return container.InspectResponse{}, err
	}
	for key, instance := range e.containers {
		if instance == c {
			id = key
			break
		}
	}
	return container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{ID: id, Name: c.name, State: &container.State{Running: c.running, ExitCode: int(c.exit)}}, Config: c.config}, nil
}
func (e *Engine) ContainerStart(_ context.Context, id string, _ container.StartOptions) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, err := e.find(id)
	if err != nil {
		return err
	}
	e.starts++
	c.running = true
	e.events = append(e.events, Event{Operation: "start", ID: id, Name: c.name})
	if !e.KeepRunning {
		e.end(c, e.ExitCode)
	}
	return nil
}
func (e *Engine) ContainerStop(_ context.Context, id string, opts container.StopOptions) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, err := e.find(id)
	if err != nil {
		return err
	}
	e.events = append(e.events, Event{Operation: "stop", ID: id, Name: c.name, Timeout: opts.Timeout})
	if e.StopError != nil {
		return e.StopError
	}
	e.end(c, 143)
	return nil
}
func (e *Engine) ContainerRemove(_ context.Context, id string, opts container.RemoveOptions) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, err := e.find(id)
	if err != nil {
		return err
	}
	if c.running && !opts.Force {
		return errdefs.ErrConflict
	}
	e.events = append(e.events, Event{Operation: "remove", ID: id, Name: c.name, Force: opts.Force})
	e.end(c, 137)
	for key, v := range e.containers {
		if v == c {
			delete(e.containers, key)
		}
	}
	return nil
}
func (e *Engine) ContainerLogs(ctx context.Context, id string, _ container.LogsOptions) (io.ReadCloser, error) {
	e.mu.Lock()
	c, err := e.find(id)
	e.mu.Unlock()
	if err != nil {
		return nil, err
	}
	reader, writer := io.Pipe()
	go func() {
		_, _ = stdcopy.NewStdWriter(writer, stdcopy.Stdout).Write([]byte("fake runner output\n"))
		select {
		case <-ctx.Done():
		case <-c.done:
		}
		_ = writer.Close()
	}()
	return reader, nil
}
func (e *Engine) ContainerWait(ctx context.Context, id string, _ container.WaitCondition) (<-chan container.WaitResponse, <-chan error) {
	results := make(chan container.WaitResponse, 1)
	errs := make(chan error, 1)
	e.mu.Lock()
	c, err := e.find(id)
	e.mu.Unlock()
	if err != nil {
		errs <- err
		return results, errs
	}
	go func() {
		select {
		case <-ctx.Done():
			errs <- ctx.Err()
		case <-c.done:
			e.mu.Lock()
			code := c.exit
			if c.autoRemove {
				delete(e.containers, id)
			}
			e.mu.Unlock()
			results <- container.WaitResponse{StatusCode: code}
		}
	}()
	return results, errs
}
