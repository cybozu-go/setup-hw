package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/cybozu-go/log"

	"github.com/cybozu-go/setup-hw/lib"
)

func initDell(ctx context.Context) error {
	if err := setupDell(ctx); err != nil {
		return err
	}
	if err := resetDell(ctx); err != nil {
		log.Warn("failed to reset iDRAC", map[string]interface{}{
			log.FnError: err,
		})
	}

	return nil
}

func setupDell(ctx context.Context) error {
	if _, err := lib.CommandOutput(ctx, "/usr/libexec/instsvcdrv-helper", "start"); err != nil {
		return err
	}
	if _, err := lib.CommandOutput(ctx, "/usr/bin/racadm", "remoteimage", "-d"); err != nil {
		return err
	}
	return nil
}

func resetDell(ctx context.Context) error {
	/*
		Depending on the F/W version, the option “soft” is required or an error occurs if given.
		Therefore, change the option and execute twice.
		This behavior has been verified at the link
		https://github.com/cybozu-private/neco-ops/issues/4113
	*/
	_, softErr := lib.CommandOutput(ctx, "/usr/bin/racadm", "racreset", "soft")
	_, plainErr := lib.CommandOutput(ctx, "/usr/bin/racadm", "racreset")

	if softErr == nil || plainErr == nil {
		return nil
	}

	return errors.Join(
		fmt.Errorf("racreset soft: %w", softErr),
		fmt.Errorf("racreset: %w", plainErr),
	)
}
