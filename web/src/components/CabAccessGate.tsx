import { type FormEvent, useEffect, useRef, useState } from "react";
import type { CabView } from "../types";

export function isCabApproved(cab: CabView): boolean {
  return cab.membership_status === "approved" || cab.can_admin;
}

export function cabOptionSuffix(cab: CabView): string {
  if (cab.can_admin) return " · Admin";
  switch (cab.membership_status) {
    case "approved":
      return " · Approved";
    case "pending":
      return " · Pending";
    case "blocked":
      return " · Blocked";
    default:
      return " · Request access";
  }
}

export interface CabAccessGateProps {
  cab: CabView;
  initialDisplayName?: string;
  onJoin: (cabID: string, displayName: string) => Promise<void>;
  onRefresh: () => void;
}

export function CabAccessGate({
  cab,
  initialDisplayName = "",
  onJoin,
  onRefresh,
}: CabAccessGateProps) {
  const [displayName, setDisplayName] = useState(initialDisplayName);
  const editedRef = useRef(false);
  const [joining, setJoining] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    if (!editedRef.current && initialDisplayName) {
      setDisplayName(initialDisplayName);
    }
  }, [initialDisplayName]);

  useEffect(() => {
    setError("");
  }, [cab.id]);

  const handleSubmit = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    if (joining) return;
    setError("");
    const clean = displayName.trim();
    if (!clean) {
      setError("Enter a display name (1–40 characters).");
      return;
    }
    setJoining(true);
    try {
      await onJoin(cab.id, clean);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not submit access request.");
    } finally {
      setJoining(false);
    }
  };

  if (cab.membership_status === "pending") {
    return (
      <section className="rounded-2xl border border-warn/35 bg-warn/10 p-5 shadow-lg shadow-black/20 sm:p-6">
        <div className="flex items-start justify-between gap-3">
          <div>
            <h2 className="text-base font-semibold text-amber-100">Access request pending</h2>
            <p className="mt-1.5 text-sm leading-relaxed text-amber-100/85">
              Your request for <strong className="font-semibold text-white">{cab.name}</strong>
              {cab.display_name ? (
                <>
                  {" "}
                  as <strong className="font-semibold text-white">{cab.display_name}</strong>
                </>
              ) : null}{" "}
              is waiting for an arcade admin to approve it. This page refreshes automatically.
            </p>
          </div>
          <span
            className="mt-1 h-2.5 w-2.5 shrink-0 animate-pulse-dot rounded-full bg-warn"
            aria-hidden="true"
          />
        </div>
        <button
          type="button"
          onClick={onRefresh}
          className="mt-4 inline-flex min-h-11 items-center justify-center rounded-xl border border-warn/40 bg-bg/50 px-4 text-sm font-semibold text-amber-100 transition hover:bg-bg/80"
        >
          Check status
        </button>
      </section>
    );
  }

  if (cab.membership_status === "blocked") {
    return (
      <section className="rounded-2xl border border-danger/35 bg-danger/10 p-5 shadow-lg shadow-black/20 sm:p-6">
        <h2 className="text-base font-semibold text-red-100">Access blocked</h2>
        <p className="mt-1.5 text-sm leading-relaxed text-red-100/85">
          Your access to <strong className="font-semibold text-white">{cab.name}</strong> is
          blocked by an arcade admin. Contact the arcade if you think this is a mistake.
        </p>
      </section>
    );
  }

  return (
    <section className="rounded-2xl border border-border bg-surface p-5 shadow-xl shadow-black/25 sm:p-6">
      <h2 className="text-lg font-semibold text-ink">Request access to {cab.name}</h2>
      <p className="mt-1.5 text-sm leading-relaxed text-muted">
        Pick a display name for this arcade. Only arcade admins see it — never your Google email,
        name, or photo.
      </p>

      {error ? (
        <div
          role="alert"
          className="mt-4 rounded-xl border border-danger/35 bg-danger/10 px-3.5 py-2.5 text-sm text-red-200"
        >
          {error}
        </div>
      ) : null}

      <form onSubmit={(e) => void handleSubmit(e)} className="mt-4 max-w-md space-y-4">
        <label className="block space-y-1.5">
          <span className="text-xs font-medium text-muted">Display name</span>
          <input
            type="text"
            required
            minLength={1}
            maxLength={40}
            value={displayName}
            onChange={(e) => {
              editedRef.current = true;
              setDisplayName(e.target.value);
            }}
            placeholder="Your handle or nickname"
            autoComplete="nickname"
            className="min-h-11 w-full rounded-xl border border-border-strong bg-bg px-3.5 py-2 text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
          />
        </label>

        <button
          type="submit"
          disabled={joining}
          className="inline-flex min-h-11 w-full items-center justify-center rounded-xl bg-accent px-5 text-sm font-semibold text-white shadow-sm shadow-accent/25 transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-55 sm:w-auto"
        >
          {joining ? "Submitting…" : "Request access"}
        </button>
      </form>
    </section>
  );
}
