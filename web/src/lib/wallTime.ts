/** Splits a moment into the parts of a clock on the wall in the given time zone, as if they were UTC. */
function wallClock(ms: number, timeZone: string): number {
  const parts: Record<string, number> = {};
  const format = new Intl.DateTimeFormat("en-US", {
    timeZone,
    hourCycle: "h23",
    year: "numeric",
    month: "numeric",
    day: "numeric",
    hour: "numeric",
    minute: "numeric",
  });
  for (const { type, value } of format.formatToParts(ms)) parts[type] = Number(value);
  return Date.UTC(parts.year, parts.month - 1, parts.day, parts.hour, parts.minute);
}

function usableZone(timeZone: string): string | undefined {
  try {
    return new Intl.DateTimeFormat("en-US", { timeZone }).resolvedOptions().timeZone;
  } catch {
    return undefined;
  }
}

/** The value of a datetime-local input for a moment in the arcade's time zone, for example 2026-12-29T17:05. */
export function toWallTime(ms: number, timeZone: string): string {
  const zone = usableZone(timeZone) ?? "UTC";
  return new Date(wallClock(ms, zone)).toISOString().slice(0, 16);
}

/** The moment that a datetime-local input means in the arcade's time zone, or null if it has no usable value. */
export function fromWallTime(value: string, timeZone: string): number | null {
  const wall = Date.parse(`${value}Z`);
  if (!value || Number.isNaN(wall)) return null;
  const zone = usableZone(timeZone) ?? "UTC";
  // The offset can differ between the two guesses on the day that the clocks change.
  const guess = wall - (wallClock(wall, zone) - wall);
  return wall - (wallClock(guess, zone) - guess);
}
