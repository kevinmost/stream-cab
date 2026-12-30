import "../styles.css";

import { type FormEvent, StrictMode, useCallback, useEffect, useMemo, useState } from "react";
import { createRoot } from "react-dom/client";

import { BrandHeader } from "../components/BrandHeader";
import { useConfirmDialog } from "../components/ConfirmDialog";
import { LoggingSettings } from "../components/LoggingSettings";
import {
  AUTH_ERROR_MESSAGES,
  ArcadeCard,
  CreateArcadeForm,
  GoogleIcon,
  inviteStatus,
} from "../components/PlatformUI";
import { platformAPI } from "../lib/api";
import { copyToClipboard, parseHubPageConfig } from "../lib/hub";
import type { InviteCodeItem, PlatformArcadeSummary, PlatformMeResponse } from "../types";

function InviteCodeList({
  invites,
  emptyText,
  copiedCode,
  revokingCodes,
  onCopy,
  onRevoke,
}: {
  invites: InviteCodeItem[];
  emptyText: string;
  copiedCode: string;
  revokingCodes: Record<string, boolean>;
  onCopy: (code: string) => void;
  onRevoke: (code: string) => void;
}) {
  if (invites.length === 0) {
    return <p className="text-xs text-subtle">{emptyText}</p>;
  }
  return (
    <ul className="divide-y divide-border rounded-md border border-border bg-bg/50">
      {invites.map((inv) => {
        const st = inviteStatus(inv);
        const revoking = Boolean(revokingCodes[inv.code]);
        return (
          <li
            key={inv.code}
            className="flex flex-wrap items-center justify-between gap-2.5 px-3 py-2.5"
          >
            <div className="min-w-0">
              <div className="flex flex-wrap items-center gap-2">
                <code className="font-mono text-xs font-semibold text-ink">{inv.code}</code>
                <span className={`text-xs ${st.className}`}>{st.label}</span>
              </div>
              {inv.label ? (
                <div className="mt-0.5 truncate text-xs text-subtle">{inv.label}</div>
              ) : null}
            </div>
            {st.active ? (
              <div className="flex shrink-0 items-center gap-2">
                <button
                  type="button"
                  onClick={() => onCopy(inv.code)}
                  className="min-h-6 pointer-coarse:min-h-11 rounded-md border border-border-strong bg-elevated px-2.5 py-1 text-[11px] font-medium text-ink transition hover:bg-border"
                >
                  {copiedCode === inv.code ? "Copied ✓" : "Copy"}
                </button>
                <button
                  type="button"
                  disabled={revoking}
                  onClick={() => onRevoke(inv.code)}
                  className="min-h-6 pointer-coarse:min-h-11 rounded-md border border-danger/40 bg-danger/15 px-2.5 py-1 text-[11px] font-semibold text-danger-ink transition hover:bg-danger/25 disabled:cursor-not-allowed disabled:opacity-50"
                >
                  {revoking ? "Revoking…" : "Revoke"}
                </button>
              </div>
            ) : null}
          </li>
        );
      })}
    </ul>
  );
}

function SuperAdminApp() {
  const cfg = useMemo(() => parseHubPageConfig(), []);
  const { confirm, dialog: confirmDialog } = useConfirmDialog();

  const [loading, setLoading] = useState(true);
  const [me, setMe] = useState<PlatformMeResponse | null>(null);
  const [error, setError] = useState("");
  const [status, setStatus] = useState("");
  const [signingOut, setSigningOut] = useState(false);
  const [subCopied, setSubCopied] = useState(false);

  // Claim super-admin invite form
  const [inviteCode, setInviteCode] = useState("");
  const [redeeming, setRedeeming] = useState(false);

  // Separate arcade-creation invite state (AR-XXXX-XXXX)
  const [arcadeInviteLabel, setArcadeInviteLabel] = useState("");
  const [generatingArcadeInvite, setGeneratingArcadeInvite] = useState(false);
  const [freshArcadeCode, setFreshArcadeCode] = useState("");

  // Separate super-admin invite state (SA-XXXX-XXXX)
  const [superInviteLabel, setSuperInviteLabel] = useState("");
  const [generatingSuperInvite, setGeneratingSuperInvite] = useState(false);
  const [freshSuperCode, setFreshSuperCode] = useState("");

  // Shared copy/revoke/remove/delete state
  const [copiedCode, setCopiedCode] = useState("");
  const [revokingCodes, setRevokingCodes] = useState<Record<string, boolean>>({});
  const [removingSubs, setRemovingSubs] = useState<Record<string, boolean>>({});
  const [deletingSlugs, setDeletingSlugs] = useState<Record<string, boolean>>({});

  const loadMe = useCallback(async () => {
    const data = await platformAPI.getMe();
    setMe(data);
  }, []);

  useEffect(() => {
    const searchParams = new URLSearchParams(window.location.search);
    const authErr = searchParams.get("auth_error");
    if (authErr) {
      setError(AUTH_ERROR_MESSAGES[authErr] || `Sign-in failed (${authErr}). Please try again.`);
      searchParams.delete("auth_error");
      const qs = searchParams.toString();
      window.history.replaceState(
        {},
        "",
        window.location.pathname + (qs ? `?${qs}` : "") + window.location.hash,
      );
    }

    void loadMe()
      .catch((err) => {
        setError(err instanceof Error ? err.message : "Could not load account status.");
      })
      .finally(() => {
        setLoading(false);
      });
  }, [loadMe]);

  async function handleCopySub() {
    const sub = me?.user?.sub || "";
    if (!sub) return;
    if (await copyToClipboard(sub)) {
      setSubCopied(true);
      window.setTimeout(() => setSubCopied(false), 1500);
    }
  }

  async function handleCopyCode(code: string) {
    if (!code) return;
    if (await copyToClipboard(code)) {
      setCopiedCode(code);
      window.setTimeout(() => setCopiedCode((curr) => (curr === code ? "" : curr)), 1500);
    }
  }

  async function handleSignOut() {
    setSigningOut(true);
    try {
      await platformAPI.logout();
    } finally {
      window.location.reload();
    }
  }

  async function handleClaimSuperAdmin(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setError("");
    setStatus("");
    const cleanCode = inviteCode.trim().toUpperCase();
    if (!cleanCode) {
      setError("Enter a one-time Super-Admin invite code (SA-XXXX-XXXX).");
      return;
    }
    setRedeeming(true);
    try {
      await platformAPI.redeemInvite(cleanCode, "super_admin");
      setInviteCode("");
      await loadMe();
      setStatus("You are now a Hub Super-Admin.");
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not redeem super-admin invite code.");
    } finally {
      setRedeeming(false);
    }
  }

  async function handleGenerateArcadeInvite(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setError("");
    setStatus("");
    setGeneratingArcadeInvite(true);
    try {
      const { invite } = await platformAPI.createInvite(
        arcadeInviteLabel.trim(),
        "arcade_create",
      );
      setArcadeInviteLabel("");
      setFreshArcadeCode(invite.code);
      setMe((prev) =>
        prev ? { ...prev, invite_codes: [invite, ...(prev.invite_codes || [])] } : prev,
      );
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to generate arcade invite code.");
    } finally {
      setGeneratingArcadeInvite(false);
    }
  }

  async function handleGenerateSuperInvite(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setError("");
    setStatus("");
    setGeneratingSuperInvite(true);
    try {
      const { invite } = await platformAPI.createInvite(superInviteLabel.trim(), "super_admin");
      setSuperInviteLabel("");
      setFreshSuperCode(invite.code);
      setMe((prev) =>
        prev ? { ...prev, invite_codes: [invite, ...(prev.invite_codes || [])] } : prev,
      );
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to generate super-admin invite code.");
    } finally {
      setGeneratingSuperInvite(false);
    }
  }

  async function handleRevokeInvite(code: string) {
    setError("");
    setStatus("");
    setRevokingCodes((prev) => ({ ...prev, [code]: true }));
    try {
      await platformAPI.deleteInvite(code);
      setMe((prev) =>
        prev
          ? {
              ...prev,
              invite_codes: (prev.invite_codes || []).filter((inv) => inv.code !== code),
            }
          : prev,
      );
      if (freshArcadeCode === code) setFreshArcadeCode("");
      if (freshSuperCode === code) setFreshSuperCode("");
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to revoke invite code.");
    } finally {
      setRevokingCodes((prev) => {
        const next = { ...prev };
        delete next[code];
        return next;
      });
    }
  }

  async function handleRemoveSuperAdmin(targetSub: string) {
    const label = targetSub === me?.user?.sub ? "yourself" : targetSub;
    const confirmed = await confirm({
      title: "Remove Super-Admin access?",
      message: `Remove Hub Super-Admin access from ${label}?`,
      confirmLabel: "Remove Super-Admin",
    });
    if (!confirmed) {
      return;
    }
    setError("");
    setStatus("");
    setRemovingSubs((prev) => ({ ...prev, [targetSub]: true }));
    try {
      await platformAPI.removeSuperAdmin(targetSub);
      await loadMe();
      setStatus(`Removed super-admin access from ${label}.`);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to remove super-admin.");
    } finally {
      setRemovingSubs((prev) => {
        const next = { ...prev };
        delete next[targetSub];
        return next;
      });
    }
  }

  async function handleDeleteArcade(arcade: PlatformArcadeSummary) {
    const displayName = arcade.name || arcade.slug;
    const confirmed = await confirm({
      title: `Delete arcade "${displayName}"?`,
      message: `Permanently delete arcade "${displayName}" (${arcade.slug})? Its configuration will be removed and players will no longer be able to open /a/${arcade.slug}.`,
      confirmLabel: "Delete Arcade",
    });
    if (!confirmed) {
      return;
    }
    setError("");
    setStatus("");
    setDeletingSlugs((prev) => ({ ...prev, [arcade.slug]: true }));
    try {
      await platformAPI.deleteArcade(arcade.slug);
      setStatus(`Deleted arcade "${arcade.name || arcade.slug}" (${arcade.slug}).`);
      await loadMe();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to delete arcade.");
    } finally {
      setDeletingSlugs((prev) => {
        const next = { ...prev };
        delete next[arcade.slug];
        return next;
      });
    }
  }

  const user = me?.user;
  const allArcades = me?.all_arcades || [];
  const allInvites = me?.invite_codes || [];
  const arcadeInvites = allInvites.filter((inv) => inv.kind === "arcade_create");
  const superAdminInvites = allInvites.filter((inv) => inv.kind === "super_admin");
  const superAdminSubs = me?.super_admin_subs || [];
  const signInHref = "/auth/google/login?return_to=/super-admin&scope=signin";

  return (
    <main className="mx-auto flex min-h-screen w-full max-w-3xl flex-col px-4 py-10 sm:px-6 sm:py-12">
      <BrandHeader
        title="Stream Cab Super-Admin"
        subtitle="Every arcade on this server, and who can run it"
        action={
          <a
            href="/admin"
            className="inline-flex items-center rounded-md border border-border bg-surface px-3 py-1.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
          >
            ← Admin Hub
          </a>
        }
      />

      {error ? (
        <div
          role="alert"
          className="mb-4 flex items-start justify-between gap-3 rounded-md border border-danger/35 bg-danger/10 px-4 py-3 text-sm text-danger-ink"
        >
          <span>{error}</span>
          <button
            type="button"
            onClick={() => setError("")}
            className="shrink-0 text-xs font-medium text-danger-ink hover:text-ink"
          >
            Dismiss
          </button>
        </div>
      ) : null}

      {status ? (
        <div
          role="status"
          className="mb-4 flex items-start justify-between gap-3 rounded-md border border-ok/35 bg-ok/10 px-4 py-3 text-sm text-ok-ink"
        >
          <span>{status}</span>
          <button
            type="button"
            onClick={() => setStatus("")}
            className="shrink-0 text-xs font-medium text-ok-ink hover:text-ink"
          >
            Dismiss
          </button>
        </div>
      ) : null}

      {loading ? (
        <div className="rounded-lg border border-border bg-surface p-8 text-center text-sm text-muted">
          Loading…
        </div>
      ) : !me?.authenticated || !user ? (
        <section className="rounded-lg border border-border bg-surface p-6 sm:p-8">
          <h2 className="text-xl font-semibold text-ink">
            Sign in for Super-Admin access
          </h2>
          <p className="mt-2 max-w-2xl text-sm leading-relaxed text-muted">
            Sign in with Google to open the Super-Admin console or redeem a one-time{" "}
            <code className="rounded-xs bg-bg px-1 py-0.5 font-mono whitespace-nowrap text-xs text-ink">
              SA-XXXX-XXXX
            </code>{" "}
            invite code. Only{" "}
            <code className="rounded-xs bg-bg px-1 py-0.5 font-mono whitespace-nowrap text-xs text-ink">openid</code> is
            requested.
          </p>

          {me?.needs_bootstrap ? (
            <div
              role="status"
              className="mt-4 rounded-md border border-border-strong bg-elevated px-4 py-3 text-xs leading-relaxed text-muted"
            >
              <strong className="font-semibold text-ink">First-time setup:</strong> No Hub
              Super-Admin is configured yet. Sign in with Google, fetch your one-time{" "}
              <code className="rounded-xs bg-bg px-1 py-0.5 font-mono whitespace-nowrap">SA-XXXX-XXXX</code>{" "}
              bootstrap code with{" "}
              <code className="rounded-xs bg-bg px-1 py-0.5 font-mono whitespace-nowrap">
                mise run vps:bootstrap-code
              </code>{" "}
              (or from server startup logs), and redeem it here.
            </div>
          ) : null}

          {me && !me.oauth_configured ? (
            <div
              role="status"
              className="mt-4 rounded-md border border-warn/35 bg-warn/10 px-4 py-3 text-xs leading-relaxed text-warn-ink"
            >
              Google OAuth is not configured on this server yet. Set{" "}
              <code className="rounded-xs bg-bg px-1 py-0.5 font-mono whitespace-nowrap">GOOGLE_CLIENT_ID</code>{" "}
              and{" "}
              <code className="rounded-xs bg-bg px-1 py-0.5 font-mono whitespace-nowrap">GOOGLE_CLIENT_SECRET</code>{" "}
              to enable sign-in.
            </div>
          ) : (
            <div className="mt-6">
              <a
                href={signInHref}
                className="inline-flex items-center gap-2.5 rounded-md bg-white px-5 py-2.5 text-sm font-semibold text-[#1f1f1f] transition hover:bg-[#e8eaed]"
              >
                <GoogleIcon />
                <span>Sign in with Google</span>
              </a>
            </div>
          )}
        </section>
      ) : (
        <div className="space-y-6">
          {/* Zero-PII session bar */}
          <div className="space-y-3 rounded-lg border border-border bg-surface px-4 py-3.5">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div className="flex min-w-0 items-center gap-3">
                <div className="min-w-0">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="text-sm font-semibold text-ink">Signed in</span>
                    {me.is_super_admin ? (
                      <span className="text-xs text-muted">Super-Admin</span>
                    ) : null}
                  </div>
                  <div className="text-xs text-muted">
                    We store your account ID, not your name, email, or photo.
                  </div>
                </div>
              </div>

              <div className="flex flex-wrap items-center gap-2">
                <a
                  href="/admin"
                  className="rounded-md border border-border-strong bg-elevated px-3 py-1.5 text-xs font-medium text-ink transition hover:bg-border"
                >
                  Admin Hub
                </a>
                <button
                  type="button"
                  disabled={signingOut}
                  onClick={() => void handleSignOut()}
                  className="rounded-md border border-border bg-bg px-3 py-1.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-50"
                >
                  {signingOut ? "Signing out…" : "Sign out"}
                </button>
              </div>
            </div>

            <div className="flex flex-wrap items-center gap-2 rounded-md border border-border bg-bg px-3 py-2">
              <span className="shrink-0 text-[11px] font-medium text-subtle">
                Account ID (<code className="font-mono text-muted">sub</code>):
              </span>
              <code className="min-w-0 flex-1 break-all font-mono text-xs text-ink">
                {user.sub}
              </code>
              <button
                type="button"
                onClick={() => void handleCopySub()}
                className="min-h-6 pointer-coarse:min-h-11 shrink-0 rounded-md border border-border-strong bg-elevated px-2.5 py-1 text-[11px] font-medium text-ink transition hover:bg-border"
              >
                {subCopied ? "Copied ✓" : "Copy"}
              </button>
            </div>
          </div>

          {!me.is_super_admin ? (
            <>
              {me.needs_bootstrap ? (
                <div
                  role="status"
                  className="rounded-md border border-border-strong bg-elevated px-4 py-3 text-xs leading-relaxed text-muted"
                >
                  <strong className="font-semibold text-ink">First-time setup:</strong> No Hub
                  Super-Admin is configured yet. Find the one-time{" "}
                  <code className="rounded-xs bg-bg px-1 py-0.5 font-mono whitespace-nowrap">SA-XXXX-XXXX</code>{" "}
                  bootstrap code using{" "}
                  <code className="rounded-xs bg-bg px-1 py-0.5 font-mono whitespace-nowrap">
                    mise run vps:bootstrap-code
                  </code>{" "}
                  (or in server startup logs) and redeem it below.
                </div>
              ) : null}

              <section className="rounded-lg border border-border bg-surface p-5 sm:p-6">
                <h2 className="text-base font-semibold text-ink">Claim Super-Admin access</h2>
                <p className="mt-1 text-xs text-muted">
                  Enter a one-time Super-Admin invite code (starts with{" "}
                  <code className="font-mono text-ink">SA-</code>) to access platform management.
                </p>

                <form onSubmit={(e) => void handleClaimSuperAdmin(e)} className="mt-5 space-y-4">
                  <label className="block max-w-md space-y-1.5">
                    <span className="text-xs font-medium text-muted">Super-Admin invite code</span>
                    <input
                      type="text"
                      required
                      value={inviteCode}
                      onChange={(e) => setInviteCode(e.target.value.toUpperCase())}
                      placeholder="SA-XXXX-XXXX"
                      autoComplete="off"
                      autoCapitalize="characters"
                      spellCheck={false}
                      className="w-full rounded-md border border-control bg-bg px-3.5 py-2.5 font-mono text-sm tracking-wider text-ink placeholder:tracking-normal placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                    />
                  </label>

                  <button
                    type="submit"
                    disabled={redeeming}
                    className="inline-flex items-center justify-center rounded-md bg-accent px-5 py-2.5 text-sm font-medium text-on-accent transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:bg-elevated disabled:text-subtle"
                  >
                    {redeeming ? "Redeeming…" : "Claim Super-Admin access"}
                  </button>
                </form>

                <p className="mt-5 border-t border-border pt-4 text-xs text-subtle">
                  Looking to create an arcade (
                  <code className="font-mono text-muted">AR-XXXX-XXXX</code>) or join an arcade as
                  Co-Admin (<code className="font-mono text-muted">CO-XXXX-XXXX</code>)? Go to the{" "}
                  <a href="/admin" className="font-medium text-accent underline hover:text-accent-hover">
                    Admin Hub
                  </a>
                  .
                </p>
              </section>
            </>
          ) : (
            <>
              {/* Section 1: Arcades */}
              <section className="space-y-6 rounded-lg border border-border bg-surface p-5 sm:p-6">
                <div>
                  <h2 className="text-lg font-semibold text-ink">Arcades</h2>
                  <p className="mt-0.5 text-xs text-muted">
                    Create new arcades directly, issue one-time{" "}
                    <code className="font-mono text-ink">AR-XXXX-XXXX</code> arcade creation
                    invites, and manage or delete any arcade on this hub.
                  </p>
                </div>

                {/* Create an arcade */}
                <div className="space-y-3 border-t border-border pt-5">
                  <h3 className="text-sm font-semibold text-ink">Create an arcade</h3>
                  <CreateArcadeForm
                    host={cfg.host}
                    requireInviteCode={false}
                    active
                    submitLabel="Create arcade"
                    onError={(msg) => {
                      setError(msg);
                      if (msg) setStatus("");
                    }}
                    onCreated={(arcade) => {
                      setStatus(`Created arcade "${arcade.name || arcade.slug}" (/a/${arcade.slug}).`);
                      void loadMe();
                    }}
                  />
                </div>

                {/* Arcade invite codes */}
                <div className="space-y-3 border-t border-border pt-5">
                  <div className="flex items-baseline justify-between gap-2">
                    <h3 className="text-sm font-semibold text-ink">
                      Arcade invite codes
                    </h3>
                    <span className="font-mono text-[11px] text-subtle">AR-XXXX-XXXX</span>
                  </div>
                  <p className="text-xs text-subtle">
                    Share one-time <code className="font-mono text-muted">AR-</code> codes with
                    arcade owners so they can launch an arcade at{" "}
                    <a href="/admin" className="underline hover:text-ink">
                      /admin
                    </a>
                    .
                  </p>
                  <form
                    onSubmit={(e) => void handleGenerateArcadeInvite(e)}
                    className="flex flex-col gap-2 sm:flex-row"
                  >
                    <input
                      type="text"
                      maxLength={60}
                      value={arcadeInviteLabel}
                      onChange={(e) => setArcadeInviteLabel(e.target.value)}
                      placeholder="Optional label (e.g. Round1 Downtown)"
                      className="min-w-0 flex-1 rounded-md border border-control bg-bg px-3.5 py-2 text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                    />
                    <button
                      type="submit"
                      disabled={generatingArcadeInvite}
                      className="shrink-0 rounded-md bg-accent px-4 py-2 text-xs font-semibold text-on-accent transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:bg-elevated disabled:text-subtle"
                    >
                      {generatingArcadeInvite ? "Generating…" : "Generate invite"}
                    </button>
                  </form>

                  {freshArcadeCode ? (
                    <div className="flex flex-wrap items-center gap-2 rounded-md border border-ok/35 bg-ok/10 px-3.5 py-2.5">
                      <span className="text-xs text-ok-ink">New arcade code:</span>
                      <code className="flex-1 font-mono text-sm font-semibold tracking-wider text-ink">
                        {freshArcadeCode}
                      </code>
                      <button
                        type="button"
                        onClick={() => void handleCopyCode(freshArcadeCode)}
                        className="min-h-6 pointer-coarse:min-h-11 rounded-md border border-ok/40 bg-elevated px-3 py-1 text-xs font-medium text-ink transition hover:bg-border"
                      >
                        {copiedCode === freshArcadeCode ? "Copied ✓" : "Copy code"}
                      </button>
                    </div>
                  ) : null}

                  <InviteCodeList
                    invites={arcadeInvites}
                    emptyText="No arcade creation invite codes issued yet."
                    copiedCode={copiedCode}
                    revokingCodes={revokingCodes}
                    onCopy={(code) => void handleCopyCode(code)}
                    onRevoke={(code) => void handleRevokeInvite(code)}
                  />
                </div>

                {/* All arcades */}
                <div className="border-t border-border pt-5">
                  <div className="flex items-baseline justify-between gap-2">
                    <h3 className="text-sm font-semibold text-ink">All arcades</h3>
                    <span className="text-xs text-subtle">{allArcades.length} total</span>
                  </div>
                  {allArcades.length === 0 ? (
                    <p className="mt-3 text-xs text-subtle">No arcades created yet.</p>
                  ) : (
                    <ul className="mt-3 divide-y divide-border">
                      {allArcades.map((arcade) => (
                        <ArcadeCard
                          key={arcade.slug}
                          arcade={arcade}
                          host={cfg.host}
                          showDelete
                          deleting={Boolean(deletingSlugs[arcade.slug])}
                          onDelete={(a) => void handleDeleteArcade(a)}
                        />
                      ))}
                    </ul>
                  )}
                </div>
              </section>

              {/* Section 2: Super-Admins */}
              <section className="space-y-6 rounded-lg border border-border bg-surface p-5 sm:p-6">
                <div>
                  <h2 className="text-lg font-semibold text-ink">Super-Admins</h2>
                  <p className="mt-0.5 text-xs text-muted">
                    Invite additional Hub Super-Admins with one-time{" "}
                    <code className="font-mono text-ink">SA-XXXX-XXXX</code> codes and manage who
                    has full platform access.
                  </p>
                </div>

                {/* Super-Admin invite codes */}
                <div className="space-y-3 border-t border-border pt-5">
                  <div className="flex items-baseline justify-between gap-2">
                    <h3 className="text-sm font-semibold text-ink">Super-Admin invite codes</h3>
                    <span className="font-mono text-[11px] text-subtle">SA-XXXX-XXXX</span>
                  </div>
                  <p className="text-xs text-subtle">
                    Share one-time <code className="font-mono text-muted">SA-</code> codes with
                    trusted co-owners so they can claim access at{" "}
                    <code className="font-mono text-muted">/super-admin</code>.
                  </p>
                  <form
                    onSubmit={(e) => void handleGenerateSuperInvite(e)}
                    className="flex flex-col gap-2 sm:flex-row"
                  >
                    <input
                      type="text"
                      maxLength={60}
                      value={superInviteLabel}
                      onChange={(e) => setSuperInviteLabel(e.target.value)}
                      placeholder="Optional label (e.g. Co-owner)"
                      className="min-w-0 flex-1 rounded-md border border-control bg-bg px-3.5 py-2 text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                    />
                    <button
                      type="submit"
                      disabled={generatingSuperInvite}
                      className="shrink-0 rounded-md bg-accent px-4 py-2 text-xs font-semibold text-on-accent transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:bg-elevated disabled:text-subtle"
                    >
                      {generatingSuperInvite ? "Generating…" : "Generate invite"}
                    </button>
                  </form>

                  {freshSuperCode ? (
                    <div className="flex flex-wrap items-center gap-2 rounded-md border border-ok/35 bg-ok/10 px-3.5 py-2.5">
                      <span className="text-xs text-ok-ink">New super-admin code:</span>
                      <code className="flex-1 font-mono text-sm font-semibold tracking-wider text-ink">
                        {freshSuperCode}
                      </code>
                      <button
                        type="button"
                        onClick={() => void handleCopyCode(freshSuperCode)}
                        className="min-h-6 pointer-coarse:min-h-11 rounded-md border border-ok/40 bg-elevated px-3 py-1 text-xs font-medium text-ink transition hover:bg-border"
                      >
                        {copiedCode === freshSuperCode ? "Copied ✓" : "Copy code"}
                      </button>
                    </div>
                  ) : null}

                  <InviteCodeList
                    invites={superAdminInvites}
                    emptyText="No super-admin invite codes issued yet."
                    copiedCode={copiedCode}
                    revokingCodes={revokingCodes}
                    onCopy={(code) => void handleCopyCode(code)}
                    onRevoke={(code) => void handleRevokeInvite(code)}
                  />
                </div>

                {/* Current Super-Admins */}
                <div className="border-t border-border pt-5">
                  <div className="flex items-baseline justify-between gap-2">
                    <h3 className="text-sm font-semibold text-ink">Current Super-Admins</h3>
                    <span className="text-xs text-subtle">{superAdminSubs.length} total</span>
                  </div>
                  <p className="mt-0.5 text-xs text-subtle">
                    Listed by Google account ID (<code className="font-mono">sub</code>). At least
                    one must remain.
                  </p>
                  {superAdminSubs.length === 0 ? (
                    <p className="mt-3 text-xs text-subtle">No super-admins configured.</p>
                  ) : (
                    <ul className="mt-3 divide-y divide-border rounded-md border border-border bg-bg/50">
                      {superAdminSubs.map((sub) => {
                        const isSelf = sub === user.sub;
                        const removing = Boolean(removingSubs[sub]);
                        const canRemove = superAdminSubs.length > 1;
                        return (
                          <li
                            key={sub}
                            className="flex flex-wrap items-center justify-between gap-2.5 px-3 py-2.5"
                          >
                            <div className="flex min-w-0 items-center gap-2">
                              <code className="break-all font-mono text-xs text-ink">{sub}</code>
                              {isSelf ? (
                                <span className="shrink-0 text-xs font-medium text-accent">You</span>
                              ) : null}
                            </div>
                            <button
                              type="button"
                              disabled={!canRemove || removing}
                              title={
                                canRemove
                                  ? "Remove super-admin access"
                                  : "Cannot remove the last super-admin"
                              }
                              onClick={() => void handleRemoveSuperAdmin(sub)}
                              className="min-h-6 pointer-coarse:min-h-11 shrink-0 rounded-md border border-danger/40 bg-danger/15 px-2.5 py-1 text-[11px] font-semibold text-danger-ink transition hover:bg-danger/25 disabled:cursor-not-allowed disabled:opacity-45"
                            >
                              {removing ? "Removing…" : "Remove"}
                            </button>
                          </li>
                        );
                      })}
                    </ul>
                  )}
                </div>
              </section>

              {/* Section 3: Logging */}
              <LoggingSettings />
            </>
          )}
        </div>
      )}

      <footer className="mt-auto flex flex-wrap items-center justify-center gap-2 pt-10 text-xs text-subtle">
        <a href="/" className="font-medium text-muted transition hover:text-ink hover:underline">
          ← Player Finder
        </a>
        <span aria-hidden="true">·</span>
        <a
          href="/admin"
          className="font-medium text-muted transition hover:text-ink hover:underline"
        >
          Admin Hub
        </a>
        {cfg.version ? (
          <>
            <span aria-hidden="true">·</span>
            <span>Stream Cab {cfg.version}</span>
          </>
        ) : null}
        <span aria-hidden="true">·</span>
        <a href="/privacy" className="transition hover:text-muted hover:underline">
          Privacy Policy
        </a>
        <span aria-hidden="true">·</span>
        <a href="/terms" className="transition hover:text-muted hover:underline">
          Terms of Service
        </a>
      </footer>

      {confirmDialog}
    </main>
  );
}

const rootEl = document.getElementById("root");
if (rootEl) {
  createRoot(rootEl).render(
    <StrictMode>
      <SuperAdminApp />
    </StrictMode>,
  );
}
