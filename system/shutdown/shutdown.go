package shutdown

import (
	"os"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/thatsimonsguy/hvac-controller/internal/env"
	"github.com/thatsimonsguy/hvac-controller/internal/notifications"
	"github.com/thatsimonsguy/hvac-controller/internal/pinctrl"
)

// Overridable for tests
var ExitFunc = os.Exit

// FlushTimeout bounds how long Shutdown waits for queued notifications after power is cut.
var FlushTimeout = 20 * time.Second

func Shutdown() {
	if !env.Cfg.SafeMode {
		if env.Cfg.MainPowerActiveHigh {
			pinctrl.SetPin(env.Cfg.MainPowerGPIO, "op", "pn", "dl")
		} else {
			pinctrl.SetPin(env.Cfg.MainPowerGPIO, "op", "pn", "dh")
		}
		log.Info().Msg("Main power relay deactivated")
		// Relays are already off. Give queued notifications (e.g. the buffer tank shutdown alert) a
		// bounded chance to go out before the process exits.
		if !notifications.Flush(FlushTimeout) {
			log.Warn().Msg("Exiting with notifications still unsent")
		}
		ExitFunc(0)
	}
}

func ShutdownWithError(err error, msg string) {
	log.Error().Err(err).Msg(msg)
	Shutdown()
}
