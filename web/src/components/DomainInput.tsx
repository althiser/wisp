import { useId, type ComponentProps, type KeyboardEvent } from "react";
import { useCloudflare } from "../api/queries";
import { Input } from "./ui";

/**
 * Suggestions for the name being typed (the last of a comma-separated
 * list) under each domain connected to Cloudflare: "shop" or "shop.ex"
 * suggests "shop.example.com". Any other name can still be typed.
 */
export function domainSuggestions(value: string, zones: string[]): string[] {
  const i = value.lastIndexOf(",");
  const before = i >= 0 ? value.slice(0, i + 1) + " " : "";
  const last = value.slice(i + 1).trim().toLowerCase();
  if (!last || zones.length === 0) return [];
  const dot = last.lastIndexOf(".");
  const head = dot >= 0 ? last.slice(0, dot) : last;
  const tail = dot >= 0 ? last.slice(dot + 1) : "";
  const out: string[] = [];
  for (const z of zones) {
    if (last === z || last.endsWith("." + z)) continue;
    if (head && z.startsWith(tail)) out.push(before + `${head}.${z}`);
    if (dot >= 0 && tail === "" && !out.includes(before + `${head}.${z}`)) out.push(before + `${head}.${z}`);
  }
  return out.slice(0, 8);
}

/** A domains text field that suggests names under the connected Cloudflare domains. Plain when none is connected. */
export function DomainInput(props: ComponentProps<typeof Input> & { value: string }) {
  const zones = (useCloudflare().data?.domains ?? []).map((d) => d.name);
  const listId = useId();
  const options = domainSuggestions(props.value, zones);
  const handleKeyDown = (e: KeyboardEvent<HTMLInputElement>) => {
    props.onKeyDown?.(e);
    if (e.key === "Enter" && !e.defaultPrevented) {
      // Pressing Enter to accept a datalist suggestion (or confirm a domain)
      // should not submit the surrounding form.
      e.preventDefault();
    }
  };
  if (zones.length === 0) return <Input {...props} onKeyDown={handleKeyDown} />;
  return (
    <>
      <Input {...props} onKeyDown={handleKeyDown} list={listId} />
      <datalist id={listId}>
        {options.map((o) => (
          <option key={o} value={o} />
        ))}
      </datalist>
    </>
  );
}
