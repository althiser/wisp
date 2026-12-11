import type { SiteConfig, SiteType } from "../api/types";
import { Field, Input } from "./ui";

/** The single-value text settings (background processes and the switches have their own sections). */
export type ConfigKey = Exclude<keyof SiteConfig, "backgroundProcesses" | "autoDeploy" | "copyAllFiles" | "legacyOpenSSL" | "standalone" | "liveFolder" | "releaseFolder">;
export type ConfigValues = Record<ConfigKey, string>;

export const emptyConfig: ConfigValues = {
  rootDir: "",
  installCommand: "",
  buildCommand: "",
  startCommand: "",
  releaseCommand: "",
  outputDir: "",
  nodeVersion: "",
  healthPath: "",
};

export function configToValues(c: Partial<SiteConfig>): ConfigValues {
  const v = { ...emptyConfig };
  for (const k of Object.keys(emptyConfig) as ConfigKey[]) v[k] = (c[k] as string | null | undefined) ?? "";
  return v;
}

/** Only the fields that differ, with "" meaning null. */
export function configDiff(next: ConfigValues, prev: ConfigValues): Partial<SiteConfig> {
  const out: Record<string, string | null> = {};
  for (const k of Object.keys(next) as ConfigKey[]) {
    if (next[k].trim() !== prev[k].trim()) out[k] = next[k].trim() || null;
  }
  return out as Partial<SiteConfig>;
}

/** The technical settings shared by "Add site → Advanced" and the site's Settings tab. */
export function ConfigFields({
  type,
  values,
  onChange,
  errors,
  disabled,
  workspace,
}: {
  type: SiteType | null;
  values: ConfigValues;
  onChange: (key: ConfigKey, value: string) => void;
  errors: Partial<Record<ConfigKey, string>>;
  disabled?: boolean;
  /** The source is a workspace: rootDir is the app's folder. */
  workspace?: boolean;
}) {
  const isStatic = type === "static";
  const text = (key: ConfigKey, label: string, opts: { hint?: string; placeholder?: string; optional?: boolean } = {}) => (
    <Field label={label} hint={opts.hint} error={errors[key]} optional={opts.optional}>
      {(p) => (
        <Input
          {...p}
          mono
          disabled={disabled}
          spellCheck={false}
          autoComplete="off"
          placeholder={opts.placeholder}
          value={values[key]}
          onChange={(e) => onChange(key, e.target.value)}
        />
      )}
    </Field>
  );

  return (
    <div className="grid gap-5 sm:grid-cols-2">
      {text("installCommand", "Install command")}
      {text("buildCommand", "Build command", { optional: !isStatic })}
      {isStatic ? text("outputDir", "Output folder", { placeholder: "dist" }) : text("startCommand", "Start command")}
      {!isStatic && text("releaseCommand", "Release command", { optional: true, hint: "Runs before each new version starts, e.g. database migrations." })}
      {text("nodeVersion", "Node version", { placeholder: "22" })}
      {!isStatic && text("healthPath", "Health check path", { placeholder: "/", hint: "Must answer before visitors are switched over." })}
      {workspace
        ? text("rootDir", "App folder", { placeholder: "apps/web", hint: "Install and build run in the top folder." })
        : text("rootDir", "Root folder", { optional: true, placeholder: "apps/web", hint: "Only if package.json is in a subfolder." })}
    </div>
  );
}
