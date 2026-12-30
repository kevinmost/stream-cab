import type { JobItem, VideoPrivacy } from "../types";

/** Keep it in sync with DefaultVideoDescription in internal/cloudstore/types.go. */
export const DEFAULT_VIDEO_DESCRIPTION = "Exported from Stream Cab DVR.";

export interface VideoSettings {
  title: string;
  description: string;
  privacy: VideoPrivacy;
}

export const PRIVACY_OPTIONS: { value: VideoPrivacy; label: string; hint: string }[] = [
  { value: "public", label: "Public", hint: "Anyone can find and watch it." },
  { value: "unlisted", label: "Unlisted", hint: "Anyone with the link can watch it." },
  { value: "private", label: "Private", hint: "Only you can watch it." },
];

export function privacyLabel(privacy: VideoPrivacy): string {
  return PRIVACY_OPTIONS.find((o) => o.value === privacy)?.label ?? privacy;
}

/** Says why YouTube would refuse these settings, or "" if it would not. The server checks them too. */
export function videoSettingsProblem({ title, description }: VideoSettings): string {
  if (!title.trim()) return "Enter a title.";
  // YouTube counts characters in titles, but bytes in descriptions.
  if ([...title.trim()].length > 100) return "The title can have at most 100 characters.";
  if (new TextEncoder().encode(description.trim()).length > 5000) return "The description is too long for YouTube.";
  if (/[<>]/.test(title + description)) return "YouTube does not allow < or > in titles and descriptions.";
  return "";
}

/** Who can watch a finished upload. Uploads from before players could choose were all unlisted. */
export function uploadedPrivacy(job: JobItem): VideoPrivacy {
  return job.youtube_privacy || job.privacy || "unlisted";
}

/** Says so if YouTube did not use the visibility that the player chose. */
export function privacyChangedNote(job: JobItem): string {
  if (!job.privacy || !job.youtube_privacy || job.privacy === job.youtube_privacy) return "";
  return `You chose ${privacyLabel(job.privacy)}, but YouTube made this video ${privacyLabel(job.youtube_privacy)}.`;
}
