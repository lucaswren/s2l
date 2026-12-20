// "running" is persisted intent. A healthy label also requires a live process.
export function mappingState(mapping, runtime, stale = false) {
  if (mapping.status !== "running") return mapping.status;
  if (stale) return "stale";
  const health = runtime.upstream_health?.[mapping.id];
  const alive = runtime.singbox_pids?.[mapping.tun_name] > 0;
  if (!health && !alive) return runtime.startup_complete ? "dormant" : "pending";
  if (health?.local_state && health.local_state !== "healthy") return health.local_state;
  if (!alive) return "unavailable";
  return health?.state || "checking";
}
