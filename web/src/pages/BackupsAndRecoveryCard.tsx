import { useEffect, useState } from "react";
import { useBackups } from "../api/queries";
import { describeSchedule } from "../components/BackupFields";
import { Button, Card, LoadError, Skeleton, cx } from "../components/ui";
import { BackupPasswordSettings, BackupSettings, RestoreSiteFromFile } from "./BackupSettings";

const dayFmt = new Intl.DateTimeFormat(undefined, { day: "numeric", month: "short", year: "numeric" });

/**
 * Settings → Backups & recovery: consolidates default schedule/destination,
 * encryption password, and restore-from-file into one scannable card with
 * inline progressive disclosure.
 */
export function BackupsAndRecoveryCard() {
  const backups = useBackups();
  const [editingSchedule, setEditingSchedule] = useState(false);
  const [editingPassword, setEditingPassword] = useState(false);
  const [restoring, setRestoring] = useState(false);

  // "Set a backup password" on a site's Backups tab links to #backup-password.
  useEffect(() => {
    if (backups.data && window.location.hash === "#backup-password") {
      setEditingPassword(true);
      document.getElementById("backup-password")?.scrollIntoView({ block: "start" });
    }
  }, [backups.data]);

  if (backups.error && !backups.data) {
    return (
      <Card className="p-5">
        <LoadError message={backups.error.message} onRetry={() => void backups.reload()} />
      </Card>
    );
  }
  if (!backups.data) {
    return (
      <Card className="p-5">
        <Skeleton className="h-24" />
      </Card>
    );
  }

  const { settings, password } = backups.data;
  const schedLabel = describeSchedule(settings.schedule);
  const schedOn = settings.schedule.kind !== "off";

  return (
    <Card className="divide-y divide-line p-0">
      {/* Row 1: Automatic Schedule & Destination */}
      <div className="px-5 py-4">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2">
              <span className="text-[13.5px] font-semibold text-text">Automatic schedule</span>
              <span
                className={cx(
                  "inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-[11.5px] font-medium",
                  schedOn ? "border-ok/30 bg-ok-soft text-ok" : "border-line bg-subtle text-muted",
                )}
              >
                {schedOn && <span aria-hidden className="size-[6px] rounded-full bg-ok-dot" />}
                {schedLabel}
              </span>
            </div>
            <p className="mt-1 text-[12.5px] text-muted">
              Folder <span className="font-mono break-all text-text">{settings.destination || "Not set"}</span> · Keep{" "}
              <span className="font-mono text-text">{settings.keep}</span> per site
            </p>
          </div>
          <Button size="sm" variant={editingSchedule ? "primary" : "secondary"} onClick={() => setEditingSchedule((v) => !v)}>
            {editingSchedule ? "Done" : "Edit"}
          </Button>
        </div>

        {editingSchedule && (
          <div className="mt-4 border-t border-line pt-4 ns-fade-in">
            <BackupSettings />
          </div>
        )}
      </div>

      {/* Row 2: Backup Encryption Password */}
      <div id="backup-password" className="scroll-mt-20 px-5 py-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2">
              <span className="text-[13.5px] font-semibold text-text">Backup encryption password</span>
              {password.set ? (
                <span className="inline-flex items-center gap-1 text-[12px] font-medium text-ok">
                  <span aria-hidden className="size-[6px] rounded-full bg-ok-dot" />
                  Set
                </span>
              ) : (
                <span className="inline-flex items-center gap-1 text-[12px] font-medium text-muted">Not set</span>
              )}
            </div>
            <p className="mt-0.5 text-[12.5px] text-muted">
              Protects site environment variables inside backup files
              {password.set && password.setAt ? ` · Updated ${dayFmt.format(new Date(password.setAt))}` : ""}
            </p>
          </div>
          <Button size="sm" variant={editingPassword ? "primary" : "secondary"} onClick={() => setEditingPassword((v) => !v)}>
            {editingPassword ? "Done" : password.set ? "Change" : "Set password"}
          </Button>
        </div>

        {editingPassword && (
          <div className="mt-4 border-t border-line pt-4 ns-fade-in">
            <BackupPasswordSettings />
          </div>
        )}
      </div>

      {/* Row 3: Restore a Site from a Backup File */}
      <div className="px-5 py-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="min-w-0">
            <div className="text-[13.5px] font-semibold text-text">Restore a site from a backup file</div>
            <p className="mt-0.5 text-[12.5px] text-muted">Create or overwrite a site from a backup archive on disk.</p>
          </div>
          <Button size="sm" variant={restoring ? "primary" : "secondary"} onClick={() => setRestoring((v) => !v)}>
            {restoring ? "Close" : "Restore file…"}
          </Button>
        </div>

        {restoring && (
          <div className="mt-4 border-t border-line pt-4 ns-fade-in">
            <RestoreSiteFromFile />
          </div>
        )}
      </div>
    </Card>
  );
}
