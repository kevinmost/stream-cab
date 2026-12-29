import { StrictMode, useMemo } from "react";
import { createRoot } from "react-dom/client";
import { BrandHeader } from "../components/BrandHeader";
import { parseHubPageConfig } from "../lib/hub";
import "../styles.css";

function TermsPage() {
  const { contact_email: contactEmail } = useMemo(() => parseHubPageConfig(), []);

  return (
    <main className="mx-auto max-w-3xl px-4 py-6 sm:px-6 sm:py-8">
      <BrandHeader title="Terms of Service" subtitle="Stream Cab" href="/" />

      <article className="space-y-6 rounded-2xl border border-border bg-surface p-6 text-sm leading-relaxed text-muted shadow-xl shadow-black/25 sm:p-8">
        <p className="text-xs text-subtle">Last updated: December 28, 2026</p>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">
            1. Acceptance &amp; description of service
          </h2>
          <p>
            By accessing or using Stream Cab, you agree to these Terms of Service. Stream Cab
            provides an unlisted web interface that automatically saves private MP4 clips
            for songs played under a linked game tag (such as AMPass), lets players an admin has given
            live view watch live DVR video previews and extract clips from the timeline, and lets
            players optionally upload selected clips directly from participating arcade capture PCs to their own
            YouTube channels.
          </p>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">2. YouTube API Services</h2>
          <p>
            Stream Cab optionally uses YouTube API Services. If you choose to connect your YouTube
            account and upload clips, you agree to be bound by the{" "}
            <a
              href="https://www.youtube.com/t/terms"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-indigo-300 underline decoration-indigo-400/40 underline-offset-2 transition hover:text-indigo-200"
            >
              YouTube Terms of Service
            </a>{" "}
            and acknowledge the{" "}
            <a
              href="https://policies.google.com/privacy"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-indigo-300 underline decoration-indigo-400/40 underline-offset-2 transition hover:text-indigo-200"
            >
              Google Privacy Policy
            </a>
            .
          </p>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">
            3. User &amp; arcade operator responsibilities
          </h2>
          <ul className="list-disc space-y-2 pl-5">
            <li>
              <strong className="font-semibold text-ink">Players:</strong> You are responsible for
              choosing an appropriate per-arcade display name, for every clip you extract, download,
              or upload, for confirming you have permission to save or publish footage from the
              participating arcade, and for complying with local arcade rules and YouTube Community
              Guidelines. Once an arcade admin links your game tag (such as AMPass), songs you play on
              that arcade&apos;s cabs are saved automatically as private clips that delete after a
              period set by the arcade&apos;s admins (24 hours by default), or earlier when you
              reach the arcade&apos;s limit of clips per player; there is no player setting to turn this off, though you can delete individual
              clips or ask an arcade admin to unlink your tag.
            </li>
            <li>
              <strong className="font-semibold text-ink">Arcade operators:</strong> You are solely
              responsible for your cabinet capture hardware and software, continuous recording
              storage and retention, camera placement, linking and unlinking player game tags,
              automatic clip settings, player permissions, and arcade-level
              administration (including arcade settings, co-admins, and approving or moderating player access requests).
            </li>
          </ul>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">4. Third-party services &amp; storage</h2>
          <p>
            Stream Cab relies on third-party infrastructure providers including Google Cloud
            Firestore (for opaque account identifiers, invite codes, arcades and arcade admin lists,
            per-arcade display names, player access and permissions, timeline manifests
            including audio waveform peaks, clip/job metadata, and encrypted optional OAuth refresh tokens), the
            Stream Cab relay server&apos;s temporary disk cache (for on-demand live DVR segments,
            filmstrip thumbnails, and private clips streamed from the participating arcade&apos;s
            capture PC), and YouTube API Services (optional uploads directly from the arcade capture
            PC). Stream Cab does not control the availability, policies, or quotas of those
            third-party services.
          </p>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">
            5. Availability, changes &amp; termination
          </h2>
          <p>
            Stream Cab is provided &ldquo;as is&rdquo; and &ldquo;as available&rdquo; without
            warranties of any kind, express or implied. Features may change or be discontinued at
            any time. Arcade administrators may revoke player access or disconnect
            cabinets at any time, and instance administrators may remove abusive or inactive
            arcades. You may stop using Stream Cab and revoke its access to your Google account at
            any time via{" "}
            <a
              href="https://myaccount.google.com/permissions"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-indigo-300 underline decoration-indigo-400/40 underline-offset-2 transition hover:text-indigo-200"
            >
              Google Account Permissions
            </a>
            .
          </p>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">6. Limitation of liability</h2>
          <p>
            To the fullest extent permitted by applicable law, the Stream Cab contributors, instance
            operators, and participating arcade operators shall not be liable for any indirect,
            incidental, special, consequential, or punitive damages, or any loss of data, footage,
            revenue, or Google/YouTube account access arising from your use of Stream Cab.
          </p>
        </section>

        {contactEmail ? (
          <section className="space-y-2">
            <h2 className="text-base font-semibold text-ink">7. Contact</h2>
            <p>
              For support or legal inquiries about this Stream Cab instance, email{" "}
              <a
                href={`mailto:${contactEmail}`}
                className="font-medium text-indigo-300 underline decoration-indigo-400/40 underline-offset-2 transition hover:text-indigo-200"
              >
                {contactEmail}
              </a>
              .
            </p>
          </section>
        ) : null}

        <div className="flex flex-wrap items-center gap-3 pt-2">
          <a
            href="/"
            className="inline-flex items-center rounded-xl border border-border-strong bg-elevated px-4 py-2 text-xs font-semibold text-ink transition hover:bg-border"
          >
            Back to Stream Cab
          </a>
          <a
            href="/privacy"
            className="inline-flex items-center rounded-xl border border-border bg-bg/60 px-4 py-2 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
          >
            Privacy Policy
          </a>
        </div>
      </article>
    </main>
  );
}

const rootEl = document.getElementById("root");
if (rootEl) {
  createRoot(rootEl).render(
    <StrictMode>
      <TermsPage />
    </StrictMode>,
  );
}
