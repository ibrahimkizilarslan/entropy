# Random Chaos Engine

In addition to deterministic scenarios, Entropy features a **Random Chaos Engine** designed to act like a traditional Chaos Monkey. It runs in the background as a daemon and randomly targets services in your environment based on a predefined configuration.

This is ideal for continuous background testing while developing, ensuring that your code is resilient to unexpected blips.

## Configuration (`chaos.yaml`)

The Random Chaos Engine is driven by the `chaos.yaml` file (which can be auto-generated using `entropy init`).

```yaml
# How often (seconds) to select and inject a chaos action
interval: 10

# Docker container names or docker-compose service names to target
targets:
  - service-a
  - service-b

# Actions to apply
actions:
  - stop
  - restart
  - pause

# Safety settings
safety:
  max_down: 1          # Maximum containers stopped simultaneously
  cooldown: 30         # Seconds to wait between injections
  dry_run: false       # If true, log actions without executing them
```

## How It Works

1. **Start the Engine:** Run `entropy start` for foreground mode, or `entropy start --detach` to run in the background.
2. **Action Selection:** Every `interval` seconds, the engine wakes up.
3. **Safety Check:** The engine evaluates its safety rules:
    * Is it still within the `cooldown` period from the last injection? If yes, it sleeps.
    * Are `max_down` targets already stopped or paused? If yes, it brings one of them back instead of injecting a new fault.
4. **Execution:** If safety checks pass, it randomly selects a target from `targets` and an action from `actions`. It then applies the fault.
5. **Revert:** Faults with a `duration` (network and resource faults) are reverted when it expires. Everything that is still active is reverted when the engine stops.
6. **Monitoring:** You can view what the engine is doing by running `entropy logs`.

## Safety Mechanisms

Entropy is designed for local development, meaning it must be careful not to destroy your development environment completely.

*   **`max_down`**: The maximum number of targets that may be stopped or paused at the same time. Once it is reached and the `cooldown` has passed, the engine recovers one of those targets before it injects anything else.
*   **`cooldown`**: Ensures there is a breathing period between faults. If an action is injected, the engine will not inject another fault until the `cooldown` period has passed, giving orchestrators (like Docker Swarm or Kubernetes in future versions) time to react and recover.
*   **Automatic Rollback**: The engine reverts all of its faults when it is stopped. If it is killed, the next `entropy start` on the same targets reverts what was left behind; `entropy cleanup` does so immediately.
