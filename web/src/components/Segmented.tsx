export interface SegmentedOption<V extends string> {
  value: V;
  label: string;
  /** Spelled out, for a label too short to explain itself. */
  title?: string;
}

/** Joined buttons for picking exactly one of a few options. For an on/off choice, use one button. */
export function Segmented<V extends string>({
  label,
  options,
  value,
  onChange,
}: {
  /** Says what is being picked, for screen readers. */
  label: string;
  options: readonly SegmentedOption<V>[];
  value: V;
  onChange: (value: V) => void;
}) {
  return (
    <div
      role="group"
      aria-label={label}
      className="inline-flex rounded-md border border-border bg-bg p-0.5"
    >
      {options.map((option) => (
        <button
          key={option.value}
          type="button"
          aria-pressed={option.value === value}
          aria-label={option.title}
          title={option.title}
          onClick={() => onChange(option.value)}
          className="min-h-7 min-w-8 rounded-sm px-2.5 text-xs font-medium tabular-nums text-muted transition hover:text-ink aria-pressed:bg-elevated aria-pressed:text-ink pointer-coarse:min-h-10 pointer-coarse:min-w-10"
        >
          {option.label}
        </button>
      ))}
    </div>
  );
}
