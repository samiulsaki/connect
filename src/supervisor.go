package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
)

type supervisorRequest struct {
	Password []byte `json:"password,omitempty"`
	Stop     bool   `json:"stop,omitempty"`
}

func supervise(config string, input io.Reader, output, errorOutput io.Writer) error {
	decoder := json.NewDecoder(input)
	var initial supervisorRequest
	if err := decoder.Decode(&initial); err != nil {
		return fmt.Errorf("read VPN password: %w", err)
	}
	if initial.Stop {
		return errors.New("invalid initial request")
	}
	cmd := exec.Command("openconnect", "--config", config, "--passwd-on-stdin")
	cmd.Stdin = bytes.NewReader(initial.Password)
	cmd.Stdout = output
	cmd.Stderr = errorOutput
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start OpenConnect: %w", err)
	}

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	control := make(chan error, 1)
	go func() {
		for {
			var request supervisorRequest
			err := decoder.Decode(&request)
			if err == nil && !request.Stop {
				err = errors.New("invalid control request")
			}
			control <- err
			if err != nil {
				return
			}
		}
	}()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)

	for {
		select {
		case err := <-exited:
			return err
		case err := <-control:
			if err != nil {
				if !errors.Is(err, io.EOF) {
					fmt.Fprintf(errorOutput, "Control connection failed: %v\n", err)
				}
				control = nil
			}
		case <-signals:
		}
		if err := cmd.Process.Signal(os.Interrupt); err != nil && !errors.Is(err, os.ErrProcessDone) {
			fmt.Fprintf(errorOutput, "Disconnect OpenConnect failed: %v\n", err)
		}
	}
}
