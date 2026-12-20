import { ElMessageBox } from "element-plus";
import { api } from "../api/client.js";
import { tr } from "../i18n/index.js";

export async function confirmDelete(kind, id) {
  const target = await api.deletionTarget(kind, id);
  if (target.id !== id || !target._revision) throw new Error(tr("无法确认当前版本，请刷新后重试"));
  const mapping = kind === "mappings";
  const name = mapping ? target.tun_name : target.name;
  const question = mapping
    ? tr("删除该映射及其拨号账号？")
    : tr("删除该节点？关联映射需先删除。");
  const warning = mapping && target.status !== "stopped" ? tr("删除前会先停止该线路。") : "";
  try {
    await ElMessageBox.confirm(`${name || id} (${id}) · ${question}${warning}`, mapping ? tr("删除映射") : tr("删除节点"), {
      type: "warning",
      confirmButtonText: tr("删除"),
      cancelButtonText: tr("取消"),
    });
  } catch { return false; }
  await api.deleteConfirmed(kind, target);
  return true;
}
