"use strict";

const state = {
  cursor: "",
  detailController: null,
  hasMore: false,
  loading: false,
  loaded: 0,
  occurrenceCursor: "",
  occurrenceController: null,
  occurrenceRecordID: "",
  occurrenceHasMore: false,
  occurrenceLoading: false,
  occurrenceLoaded: 0,
  prompt: "",
  recordID: "",
  requestCount: 0,
  deleting: false,
  searchReceipt: "",
  searchPlanToken: "",
  searchRecordCount: 0,
  searchOccurrenceCount: 0,
  preparingSearchDeletion: false,
  deletingSearch: false,
};

const elements = {
  body: document.querySelector("#history-body"),
  connection: document.querySelector("#connection-state"),
  copy: document.querySelector("#copy-button"),
  cancelDelete: document.querySelector("#cancel-delete-button"),
  cancelDeleteSearch: document.querySelector("#cancel-delete-search-button"),
  confirmDelete: document.querySelector("#confirm-delete-button"),
  confirmDeleteSearch: document.querySelector("#confirm-delete-search-button"),
  deleteButton: document.querySelector("#delete-button"),
  deleteDialog: document.querySelector("#delete-dialog"),
  deleteMessage: document.querySelector("#delete-dialog-message"),
  deleteSearchButton: document.querySelector("#delete-search-button"),
  deleteSearchDialog: document.querySelector("#delete-search-dialog"),
  deleteSearchMessage: document.querySelector("#delete-search-dialog-message"),
  dialog: document.querySelector("#record-dialog"),
  dialogTitle: document.querySelector("#dialog-title"),
  duplicateRequests: document.querySelector("#duplicate-requests"),
  filterForm: document.querySelector("#filter-form"),
  fullPrompt: document.querySelector("#full-prompt"),
  kind: document.querySelector("#kind-input"),
  limit: document.querySelector("#limit-input"),
  loadMore: document.querySelector("#load-more-button"),
  loadMoreOccurrences: document.querySelector("#load-more-occurrences-button"),
  metadata: document.querySelector("#record-metadata"),
  newestAt: document.querySelector("#newest-at"),
  occurrenceList: document.querySelector("#occurrence-list"),
  occurrenceSummary: document.querySelector("#occurrence-summary"),
  refresh: document.querySelector("#refresh-button"),
  retainedRequests: document.querySelector("#retained-requests"),
  reset: document.querySelector("#reset-button"),
  resultSummary: document.querySelector("#result-summary"),
  search: document.querySelector("#search-input"),
  storedBytes: document.querySelector("#stored-bytes"),
  toast: document.querySelector("#toast"),
  uniqueRecords: document.querySelector("#unique-records"),
};

async function api(path, options = {}) {
  const response = await fetch(path, {
    cache: "no-store",
    ...options,
    headers: {
      Accept: "application/json",
      ...(options.headers || {}),
    },
  });
  if (response.status === 401) {
    window.location.assign("/login");
    throw new Error("登录已失效");
  }
  if (!response.ok) {
    let message = `请求失败 (${response.status})`;
    try {
      const body = await response.json();
      if (body.error) message = body.error;
    } catch {
      // Keep the status-based message.
    }
    const error = new Error(message);
    error.status = response.status;
    throw error;
  }
  if (response.status === 204) return null;
  return response.json();
}

function setConnection(status, text) {
  elements.connection.className = `status status-${status}`;
  elements.connection.textContent = text;
}

function setLoading(loading) {
  state.loading = loading;
  elements.refresh.disabled = loading;
  elements.loadMore.disabled = loading;
  elements.deleteSearchButton.disabled = loading || state.preparingSearchDeletion;
  elements.loadMore.textContent = loading ? "正在读取..." : "加载更早记录";
}

function formatBytes(value) {
  if (!Number.isFinite(value) || value < 0) return "-";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let amount = value;
  let unit = 0;
  while (amount >= 1024 && unit < units.length - 1) {
    amount /= 1024;
    unit += 1;
  }
  const precision = amount >= 100 || unit === 0 ? 0 : amount >= 10 ? 1 : 2;
  return `${amount.toFixed(precision)} ${units[unit]}`;
}

function formatTime(value) {
  if (!value) return "-";
  const parsed = new Date(value);
  if (Number.isNaN(parsed.getTime())) return value;
  return new Intl.DateTimeFormat("zh-CN", {
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
    hour12: false,
  }).format(parsed);
}

function formatCount(value) {
  const count = Number(value);
  if (!Number.isFinite(count) || count < 0) return "-";
  return new Intl.NumberFormat("zh-CN").format(count);
}

function textElement(tag, className, value) {
  const element = document.createElement(tag);
  if (className) element.className = className;
  element.textContent = value || "-";
  return element;
}

function renderRecord(record) {
  const row = document.createElement("tr");

  const timeCell = document.createElement("td");
  timeCell.append(
    textElement("span", "primary-text", formatTime(record.last_seen_at)),
    textElement("span", "secondary-text", `首次 ${formatTime(record.first_seen_at)}`),
  );

  const countCell = document.createElement("td");
  countCell.append(
    textElement("span", "count-badge", `累计第 ${formatCount(record.request_count)} 次`),
    textElement("span", "secondary-text", `保留时间线 ${formatCount(record.retained_occurrences)} 条`),
  );

  const sourceCell = document.createElement("td");
  sourceCell.append(
    textElement("span", "primary-text", record.request_kind),
    textElement("span", "secondary-text", `${record.latest_remote_ip || "-"} · ${record.model || "-"}`),
  );

  const promptCell = document.createElement("td");
  const preview = textElement("span", "prompt-preview", record.prompt_preview || "(空提示词)");
  if (record.truncated) preview.textContent += "…";
  promptCell.append(preview);

  const sizeCell = document.createElement("td");
  sizeCell.append(textElement("span", "size-value", formatBytes(record.prompt_bytes)));

  const actionCell = document.createElement("td");
  const button = textElement("button", "row-button", "查看");
  button.type = "button";
  button.addEventListener("click", () => openRecord(record.id));
  actionCell.append(button);

  row.append(timeCell, countCell, sourceCell, promptCell, sizeCell, actionCell);
  return row;
}

function showEmpty(message) {
  elements.body.replaceChildren();
  const row = document.createElement("tr");
  const cell = textElement("td", "empty-state", message);
  cell.colSpan = 6;
  row.append(cell);
  elements.body.append(row);
}

async function loadOverview() {
  const overview = await api("/api/overview");
  elements.uniqueRecords.textContent = formatCount(overview.unique_records);
  elements.retainedRequests.textContent = formatCount(overview.retained_requests);
  elements.duplicateRequests.textContent = formatCount(overview.duplicate_requests);
  elements.storedBytes.textContent = formatBytes(overview.database_bytes);
  elements.newestAt.textContent = formatTime(overview.newest_occurrence_at);
}

function queryString(reset) {
  const values = new URLSearchParams();
  values.set("limit", elements.limit.value);
  const search = elements.search.value.trim();
  const kind = elements.kind.value;
  if (search) values.set("q", search);
  if (kind) values.set("kind", kind);
  if (!reset && state.cursor) values.set("cursor", state.cursor);
  return values.toString();
}

async function loadRecords(reset) {
  if (state.loading) return;
  const submittedSearch = elements.search.value.trim();
  const submittedKind = elements.kind.value;
  const submittedQuery = queryString(reset);
  setLoading(true);
  if (reset) {
    invalidateSearchDeletion();
    state.cursor = "";
    state.loaded = 0;
    showEmpty("正在读取去重日志...");
  }
  try {
    const page = await api(`/api/records?${submittedQuery}`);
    if (reset) elements.body.replaceChildren();
    for (const record of page.records) {
      elements.body.append(renderRecord(record));
    }
    state.loaded += page.records.length;
    state.cursor = page.next_cursor || "";
    state.hasMore = Boolean(page.has_more && page.next_cursor);
    elements.loadMore.hidden = !state.hasMore;
    elements.resultSummary.textContent = `已加载 ${state.loaded} 条${state.hasMore ? "，可继续向前翻页" : ""}`;
    if (state.loaded === 0) showEmpty("没有符合条件的记录");
    if (
      reset &&
      submittedSearch &&
      page.records.length > 0 &&
      page.search_receipt &&
      elements.search.value.trim() === submittedSearch &&
      elements.kind.value === submittedKind
    ) {
      state.searchReceipt = page.search_receipt;
      elements.deleteSearchButton.hidden = false;
    }
    setConnection("ok", "读取正常");
  } catch (error) {
    if (reset) showEmpty("读取失败，请稍后重试");
    setConnection("error", "读取异常");
    showToast(error.message);
  } finally {
    setLoading(false);
  }
}

function invalidateSearchDeletion() {
  state.searchReceipt = "";
  state.searchPlanToken = "";
  state.searchRecordCount = 0;
  state.searchOccurrenceCount = 0;
  elements.deleteSearchButton.hidden = true;
}

async function refreshAll() {
  if (state.loading) return;
  setConnection("loading", "正在刷新");
  try {
    await Promise.all([loadOverview(), loadRecords(true)]);
  } catch (error) {
    setConnection("error", "读取异常");
    showToast(error.message);
  }
}

function addMetadata(label, value) {
  const wrapper = document.createElement("div");
  wrapper.append(
    textElement("dt", "", label),
    textElement("dd", "", value || "-"),
  );
  elements.metadata.append(wrapper);
}

function renderOccurrence(occurrence) {
  const item = document.createElement("li");
  const number = textElement("span", "occurrence-number", `第 ${formatCount(occurrence.number)} 次`);
  const details = document.createElement("div");
  details.append(
    textElement("span", "primary-text", formatTime(occurrence.received_at)),
    textElement("span", "secondary-text", `${occurrence.remote_ip || "-"} · ${occurrence.user_agent || "-"}`),
  );
  item.append(number, details);
  return item;
}

async function loadOccurrences(reset) {
  if (state.occurrenceLoading || !state.occurrenceRecordID) return;
  const recordID = state.occurrenceRecordID;
  const controller = new AbortController();
  state.occurrenceController = controller;
  state.occurrenceLoading = true;
  elements.loadMoreOccurrences.disabled = true;
  elements.loadMoreOccurrences.textContent = "正在读取...";
  try {
    const values = new URLSearchParams({ limit: "50" });
    if (!reset && state.occurrenceCursor) values.set("cursor", state.occurrenceCursor);
    const page = await api(`/api/records/${encodeURIComponent(recordID)}/occurrences?${values}`, {
      signal: controller.signal,
    });
    if (
      controller.signal.aborted ||
      state.occurrenceController !== controller ||
      state.occurrenceRecordID !== recordID
    ) {
      return;
    }
    if (reset) {
      elements.occurrenceList.replaceChildren();
      state.occurrenceLoaded = 0;
    }
    for (const occurrence of page.occurrences) {
      elements.occurrenceList.append(renderOccurrence(occurrence));
    }
    state.occurrenceLoaded += page.occurrences.length;
    state.occurrenceCursor = page.next_cursor || "";
    state.occurrenceHasMore = Boolean(page.has_more && page.next_cursor);
    elements.loadMoreOccurrences.hidden = !state.occurrenceHasMore;
    elements.occurrenceSummary.textContent = `已显示 ${formatCount(state.occurrenceLoaded)} 次请求${state.occurrenceHasMore ? "，可继续加载" : ""}`;
  } catch (error) {
    if (error.name === "AbortError") return;
    if (state.occurrenceController !== controller || state.occurrenceRecordID !== recordID) return;
    elements.occurrenceSummary.textContent = "请求时间线读取失败";
    showToast(error.message);
  } finally {
    if (state.occurrenceController === controller) {
      state.occurrenceController = null;
      state.occurrenceLoading = false;
      elements.loadMoreOccurrences.disabled = false;
      elements.loadMoreOccurrences.textContent = "加载更早请求";
    }
  }
}

async function openRecord(id) {
  if (state.detailController) state.detailController.abort();
  if (state.occurrenceController) {
    state.occurrenceController.abort();
    state.occurrenceController = null;
    state.occurrenceLoading = false;
  }
  const controller = new AbortController();
  state.detailController = controller;
  showToast("正在读取完整提示词");
  try {
    const record = await api(`/api/records/${encodeURIComponent(id)}`, {
      signal: controller.signal,
    });
    if (controller.signal.aborted || state.detailController !== controller) return;
    state.prompt = record.prompt || "";
    state.recordID = record.id;
    state.requestCount = Number(record.request_count) || 0;
    state.occurrenceRecordID = record.id;
    state.occurrenceCursor = "";
    state.occurrenceHasMore = false;
    elements.dialogTitle.textContent = `最近请求 ${formatTime(record.last_seen_at)}`;
    elements.fullPrompt.textContent = state.prompt || "(空提示词)";
    elements.metadata.replaceChildren();
    addMetadata("Record ID", record.id);
    addMetadata("请求类型", record.request_kind);
    addMetadata("模型", record.model);
    addMetadata("累计请求次数", `${formatCount(record.request_count)}（累计重复 ${formatCount(Math.max(0, record.request_count - 1))}）`);
    addMetadata("保留时间线", `${formatCount(record.retained_occurrences)} 条`);
    addMetadata("首次请求", formatTime(record.first_seen_at));
    addMetadata("最近请求", formatTime(record.last_seen_at));
    addMetadata("最近来源 IP", record.latest_remote_ip);
    addMetadata("提示词大小", `${formatBytes(record.prompt_bytes)} · ${record.prompt_runes} 字符`);
    addMetadata("SHA-256", record.prompt_sha256);
    elements.occurrenceList.replaceChildren();
    elements.occurrenceSummary.textContent = "正在读取请求时间线...";
    elements.loadMoreOccurrences.hidden = true;
    elements.dialog.showModal();
    elements.toast.hidden = true;
    await loadOccurrences(true);
  } catch (error) {
    if (error.name === "AbortError") return;
    if (state.detailController !== controller) return;
    showToast(error.message);
  } finally {
    if (state.detailController === controller) state.detailController = null;
  }
}

function openDeleteConfirmation() {
  if (!state.recordID || state.deleting) return;
  elements.deleteMessage.textContent =
    `这会彻底删除该提示词及其 ${formatCount(state.requestCount)} 次请求记录，且无法恢复。`;
  elements.deleteDialog.showModal();
  elements.cancelDelete.focus();
}

function clearRecordDetail() {
  if (state.detailController) {
    state.detailController.abort();
    state.detailController = null;
  }
  if (state.occurrenceController) {
    state.occurrenceController.abort();
    state.occurrenceController = null;
  }
  state.prompt = "";
  state.recordID = "";
  state.requestCount = 0;
  state.occurrenceRecordID = "";
  state.occurrenceCursor = "";
  state.occurrenceHasMore = false;
  state.occurrenceLoading = false;
  state.occurrenceLoaded = 0;
  elements.dialogTitle.textContent = "提示词详情";
  elements.fullPrompt.textContent = "";
  elements.metadata.replaceChildren();
  elements.occurrenceList.replaceChildren();
  elements.occurrenceSummary.textContent = "-";
  elements.loadMoreOccurrences.hidden = true;
}

async function deleteRecord() {
  if (!state.recordID || state.deleting) return;
  state.deleting = true;
  elements.cancelDelete.disabled = true;
  elements.confirmDelete.disabled = true;
  elements.confirmDelete.textContent = "正在删除...";
  try {
    await api(`/api/records/${encodeURIComponent(state.recordID)}`, {
      method: "DELETE",
    });
    elements.deleteDialog.close();
    elements.dialog.close();
    clearRecordDetail();
    await refreshAll();
    showToast("日志及全部请求记录已永久删除");
  } catch (error) {
    if (error.message === "record not found") {
      elements.deleteDialog.close();
      elements.dialog.close();
      clearRecordDetail();
      await refreshAll();
      showToast("该日志已不存在");
    } else {
      showToast(error.message);
    }
  } finally {
    state.deleting = false;
    elements.cancelDelete.disabled = false;
    elements.confirmDelete.disabled = false;
    elements.confirmDelete.textContent = "永久删除";
  }
}

async function prepareSearchDeletion() {
  if (!state.searchReceipt || state.preparingSearchDeletion || state.deletingSearch) return;
  const receipt = state.searchReceipt;
  state.preparingSearchDeletion = true;
  elements.deleteSearchButton.disabled = true;
  elements.deleteSearchButton.textContent = "正在统计...";
  try {
    const plan = await api("/api/search-deletions", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ search_receipt: receipt }),
    });
    if (receipt !== state.searchReceipt) return;
    if (!plan.plan_token || Number(plan.record_count) === 0) {
      invalidateSearchDeletion();
      await loadRecords(true);
      showToast("搜索结果中已没有可删除的日志");
      return;
    }
    state.searchPlanToken = plan.plan_token;
    state.searchRecordCount = Number(plan.record_count) || 0;
    state.searchOccurrenceCount = Number(plan.occurrence_count) || 0;
    elements.deleteSearchMessage.textContent =
      `搜索“${plan.search}”命中 ${formatCount(state.searchRecordCount)} 条去重日志，` +
      `包含 ${formatCount(state.searchOccurrenceCount)} 次请求。全部内容将被彻底删除，且无法恢复。`;
    elements.deleteSearchDialog.showModal();
    elements.cancelDeleteSearch.focus();
  } catch (error) {
    if (error.status === 400 || error.status === 410) {
      invalidateSearchDeletion();
      showToast("搜索状态已失效，请重新查询");
    } else {
      showToast(error.message);
    }
  } finally {
    state.preparingSearchDeletion = false;
    elements.deleteSearchButton.disabled = state.loading;
    elements.deleteSearchButton.textContent = "删除全部搜索结果";
  }
}

async function deleteSearchResults() {
  if (!state.searchPlanToken || state.deletingSearch) return;
  const planToken = state.searchPlanToken;
  state.deletingSearch = true;
  elements.cancelDeleteSearch.disabled = true;
  elements.confirmDeleteSearch.disabled = true;
  elements.confirmDeleteSearch.textContent = "正在删除...";
  try {
    const result = await api(`/api/search-deletions/${encodeURIComponent(planToken)}`, {
      method: "DELETE",
    });
    elements.deleteSearchDialog.close();
    invalidateSearchDeletion();
    await refreshAll();
    showToast(
      `已永久删除 ${formatCount(result.deleted_records)} 条日志及 ` +
      `${formatCount(result.deleted_occurrences)} 次请求`,
    );
  } catch (error) {
    if (error.status === 404 || error.status === 410) {
      elements.deleteSearchDialog.close();
      invalidateSearchDeletion();
      await loadRecords(true);
      showToast("删除确认已过期，搜索结果已刷新");
    } else {
      showToast(error.message);
    }
  } finally {
    state.deletingSearch = false;
    elements.cancelDeleteSearch.disabled = false;
    elements.confirmDeleteSearch.disabled = false;
    elements.confirmDeleteSearch.textContent = "永久删除全部结果";
  }
}

function showToast(message) {
  elements.toast.textContent = message;
  elements.toast.hidden = false;
  window.clearTimeout(showToast.timer);
  showToast.timer = window.setTimeout(() => {
    elements.toast.hidden = true;
  }, 3500);
}

elements.filterForm.addEventListener("submit", (event) => {
  event.preventDefault();
  loadRecords(true);
});

elements.reset.addEventListener("click", () => {
  elements.filterForm.reset();
  invalidateSearchDeletion();
  loadRecords(true);
});

elements.search.addEventListener("input", invalidateSearchDeletion);
elements.kind.addEventListener("change", invalidateSearchDeletion);
elements.refresh.addEventListener("click", refreshAll);
elements.loadMore.addEventListener("click", () => loadRecords(false));
elements.loadMoreOccurrences.addEventListener("click", () => loadOccurrences(false));
document.querySelector("#close-dialog-button").addEventListener("click", () => elements.dialog.close());
elements.deleteButton.addEventListener("click", openDeleteConfirmation);
elements.cancelDelete.addEventListener("click", () => elements.deleteDialog.close());
elements.confirmDelete.addEventListener("click", deleteRecord);
elements.deleteSearchButton.addEventListener("click", prepareSearchDeletion);
elements.cancelDeleteSearch.addEventListener("click", () => elements.deleteSearchDialog.close());
elements.confirmDeleteSearch.addEventListener("click", deleteSearchResults);
elements.dialog.addEventListener("click", (event) => {
  if (event.target === elements.dialog) elements.dialog.close();
});
elements.dialog.addEventListener("close", clearRecordDetail);
elements.deleteDialog.addEventListener("click", (event) => {
  if (event.target === elements.deleteDialog && !state.deleting) elements.deleteDialog.close();
});
elements.deleteDialog.addEventListener("cancel", (event) => {
  if (state.deleting) event.preventDefault();
});
elements.deleteSearchDialog.addEventListener("click", (event) => {
  if (event.target === elements.deleteSearchDialog && !state.deletingSearch) {
    elements.deleteSearchDialog.close();
  }
});
elements.deleteSearchDialog.addEventListener("cancel", (event) => {
  if (state.deletingSearch) event.preventDefault();
});
elements.copy.addEventListener("click", async () => {
  try {
    await navigator.clipboard.writeText(state.prompt);
    showToast("提示词已复制");
  } catch {
    showToast("浏览器未允许复制");
  }
});

refreshAll();
