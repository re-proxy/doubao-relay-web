'use strict';
/**
 * ConsolePoller runs an async refresh on a fixed interval without overlapping
 * runs. It pauses while the tab is hidden and supports an explicit wake so a
 * user action can refresh immediately instead of waiting for the next tick.
 */
class ConsolePoller {
  constructor({enabled, run, onError, interval = 15000}) {
    this.enabled = enabled || (() => true);
    this.run = run;
    this.onError = onError || (() => {});
    this.interval = interval;
    this.timer = null;
    this.running = false;
    this.pending = false;
  }

  start() {
    if (this.timer) return;
    const schedule = () => {
      this.timer = setTimeout(tick, this.interval);
    };
    const tick = async () => {
      this.timer = null;
      await this.fire();
      if (this.timer === null) schedule();
    };
    schedule();
  }

  stop() {
    if (this.timer) {
      clearTimeout(this.timer);
      this.timer = null;
    }
  }

  /** wake runs immediately; a call during a run is queued, not dropped. */
  wake() {
    if (this.running) {
      this.pending = true;
      return;
    }
    this.fire();
  }

  async fire() {
    if (this.running) {
      this.pending = true;
      return;
    }
    if (!this.enabled()) return;
    this.running = true;
    try {
      await this.run(new AbortController().signal);
    } catch (error) {
      this.onError(error);
    } finally {
      this.running = false;
      const again = this.pending;
      this.pending = false;
      if (again && !this.timer) {
        this.timer = setTimeout(() => {
          this.timer = null;
          this.fire();
        }, 250);
      }
    }
  }
}
