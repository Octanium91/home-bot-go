// Package e2e runs the whole bot from scratch the way it is deployed: the
// docker-compose stack (database, bot image, settings volume) with a
// stand-in for api.telegram.org (faketg), and plays its people through
// Telegram: the database step of the set-up, the wizard, a bill and its
// deletion, the settings of the bot and the restart they make, a restart of
// the container, and a database that cannot be reached at start-up.
//
// The test needs Docker and is behind the e2e build tag:
//
//	make e2e    # go test -tags e2e -count=1 -timeout 20m -v ./e2e/
//
// E2E_KEEP=1 keeps the stack (project homebot-e2e) after the test;
// E2E_CONTROL_PORT (18080) and E2E_DB_PORT (55433) move the ports it
// publishes on 127.0.0.1.
package e2e
