import { useState } from "react";
import type { ArcadeAPI } from "../../lib/api";
import { type Act, CopyRow, inputClass, Notice, primaryButton } from "./ui";

export function installerURL(publicURL: string): string {
  return `${publicURL}/install-daemon.exe`;
}

export interface PairPCProps {
  api: ArcadeAPI;
  cabID: string;
  publicURL: string;
  act: Act;
}

/** Gives a cab to the PC whose installer shows a code. */
export function PairPC({ api, cabID, publicURL, act }: PairPCProps) {
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [accepted, setAccepted] = useState(false);

  const pair = async () => {
    setBusy(true);
    setAccepted(false);
    if (await act(() => api.pairCab(cabID, code.trim()))) {
      setCode("");
      setAccepted(true);
    }
    setBusy(false);
  };

  return (
    <div className="space-y-3 text-sm text-muted">
      <ol className="list-decimal space-y-3 pl-5 marker:font-semibold marker:text-ink">
        <li className="space-y-2">
          <p>On the cab&apos;s Windows PC, open this address, then run the file it downloads:</p>
          <CopyRow text={installerURL(publicURL)} />
          <p className="text-xs text-subtle">
            If Windows warns you, choose <b>More info</b>, then <b>Run anyway</b>.
          </p>
        </li>
        <li>
          <form
            className="space-y-2"
            onSubmit={(e) => {
              e.preventDefault();
              void pair();
            }}
          >
            <label className="block space-y-2">
              <span className="block">Enter the code that the PC shows:</span>
              <input
                type="text"
                required
                autoComplete="off"
                autoCapitalize="characters"
                spellCheck={false}
                maxLength={12}
                value={code}
                onChange={(e) => setCode(e.target.value)}
                placeholder="ABCD-EFGH"
                className={`${inputClass} font-mono uppercase`}
              />
            </label>
            <p className="text-xs text-amber-200">
              Only enter a code from your own PC&apos;s screen. Never one that somebody sends you.
            </p>
            <button type="submit" disabled={busy} className={primaryButton}>
              {busy ? "Pairing…" : "Pair PC"}
            </button>
          </form>
        </li>
      </ol>
      {accepted ? <Notice tone="ok">Code accepted. The PC connects in a moment.</Notice> : null}
    </div>
  );
}
