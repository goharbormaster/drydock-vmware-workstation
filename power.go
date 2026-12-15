package main

import (
	"context"
	"fmt"
	"log/slog"

	model "github.com/goharbormaster/harbormaster/pkg/plugins"
)

func (c *VMwareWorkstationClient) GetVMIP(args model.VMArgs) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.ipLookupTimeoutDuration())
	defer cancel()

	return c.getVMIP(ctx, args.ClusterName, args.Name)
}

func (c *VMwareWorkstationClient) StartVM(args model.VMArgs) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.operationTimeoutDuration())
	defer cancel()

	id, err := c.findVMID(ctx, args.ClusterName, args.Name)
	if err != nil {
		return fmt.Errorf("finding VM %q to start: %w", args.Name, err)
	}

	state, err := c.getPowerState(ctx, id)
	if err == nil && state == model.PowerStateOn {
		slog.Info("VM is already powered on", "cluster", args.ClusterName, "name", args.Name, "id", id)
		return nil
	}

	if err := c.setPowerState(ctx, id, PowerOn); err != nil {
		return fmt.Errorf("powering on VM %q (id: %s): %w", args.Name, id, err)
	}

	slog.Info("VM powered on successfully", "cluster", args.ClusterName, "name", args.Name, "id", id)
	return nil
}

func (c *VMwareWorkstationClient) StopVM(args model.VMArgs) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.operationTimeoutDuration())
	defer cancel()

	id, err := c.findVMID(ctx, args.ClusterName, args.Name)
	if err != nil {
		return fmt.Errorf("finding VM %q to stop: %w", args.Name, err)
	}

	state, err := c.getPowerState(ctx, id)
	if err == nil && state == model.PowerStateOff {
		slog.Info("VM is already powered off", "cluster", args.ClusterName, "name", args.Name, "id", id)
		return nil
	}

	if err := c.setPowerState(ctx, id, PowerShutdown); err != nil {
		slog.Warn("graceful guest shutdown failed, falling back to hard power off",
			"cluster", args.ClusterName,
			"name", args.Name,
			"id", id,
			"error", err,
		)
		if err := c.setPowerState(ctx, id, PowerOff); err != nil {
			return fmt.Errorf("powering off VM %q (id: %s): %w", args.Name, id, err)
		}
	}

	slog.Info("VM powered off successfully", "cluster", args.ClusterName, "name", args.Name, "id", id)
	return nil
}

func (c *VMwareWorkstationClient) GetVMPowerState(args model.VMArgs) (model.PowerState, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.operationTimeoutDuration())
	defer cancel()

	id, err := c.findVMID(ctx, args.ClusterName, args.Name)
	if err != nil {
		return model.PowerStateUnknown, fmt.Errorf("finding VM %q for power state: %w", args.Name, err)
	}

	return c.getPowerState(ctx, id)
}
