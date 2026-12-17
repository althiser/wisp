export function Logo({ className }: { className?: string }) {
  return <img src={import.meta.env.BASE_URL + "favicon.svg"} width={32} height={32} alt="" className={className} />;
}
