// ── Converter Module ─────────────────────────────────────────────────

import { showToast, formatFileSize, openPreview } from './ui.js';
import { onEvent } from './events.js';
import { openCompareModal } from './compare.js';

let scanResults = [];
let selectedFiles = new Set();
let selectedExts = new Set(); // Multi-select filter for extensions
let formatsData = null;
let currentConvertJobId = null;
let convertPollTimer = null;
let showFullPaths = false;
let currentSortBy = 'name';
let conversionResults = new Map(); // path -> ConversionResult
let lastSelectedPath = null;
let lastSelectedState = true;

function escapeHtml(str) {
    return String(str ?? '')
        .replace(/&/g, '&amp;')
        .replace(/</g, '&lt;')
        .replace(/>/g, '&gt;')
        .replace(/"/g, '&quot;')
        .replace(/'/g, '&#39;');
}

const defaultVideoContainers = [
    { name: 'MP4', codecs: ['h264', 'h265', 'av1'], extensions: ['.mp4', '.m4v'] },
    { name: 'Matroska', codecs: ['h264', 'h265', 'av1', 'vp9'], extensions: ['.mkv'] },
    { name: 'WebM', codecs: ['vp9', 'vp8', 'av1'], extensions: ['.webm'] }
];

const codecDisplayNames = {
    'h264': 'H.264 (AVC)',
    'h265': 'H.265 (HEVC)',
    'av1': 'AV1',
    'vp8': 'VP8',
    'vp9': 'VP9'
};

const defaultImageExts = ['.webp', '.avif', '.jpg', '.png', '.gif', '.bmp', '.tif'];

export function initConverter() {
    loadFormats();
    bindTableSelectionEvents();
    initDeleteOrigSync();
    restoreActiveConversionJob();

    onEvent('converter', (event) => {
        const payload = event.payload || event.data || event;
        if (currentConvertJobId && payload?.id && payload.id !== currentConvertJobId) {
            return;
        }
        if (event.type === 'progress') {
            if (!currentConvertJobId) return;
            updateConvertProgress(payload);
        } else if (event.type === 'job_done') {
            if (!currentConvertJobId) return;
            stopConvertPolling();
            finishConversion(payload);
        } else if (event.type === 'job_cancelled') {
            if (!currentConvertJobId) return;
            stopConvertPolling();
            cancelConversionUI();
        }
    });

    onEvent('system', (event) => {
        if (event.type === 'reconnect' && currentConvertJobId) {
            pollConvertProgress(currentConvertJobId);
        }
    });
}

function initDeleteOrigSync() {
    const scanCb = document.getElementById('convDeleteOrig');
    const bulkCb = document.getElementById('convBulkDeleteOrig');
    const saved = localStorage.getItem('morphic_conv_delete_orig');
    if (saved === '1' || saved === '0') {
        const checked = saved === '1';
        if (scanCb) scanCb.checked = checked;
        if (bulkCb) bulkCb.checked = checked;
    } else if (scanCb && bulkCb) {
        bulkCb.checked = scanCb.checked;
    }

    const syncFrom = (source) => {
        const val = !!source.checked;
        if (scanCb && scanCb !== source) scanCb.checked = val;
        if (bulkCb && bulkCb !== source) bulkCb.checked = val;
        localStorage.setItem('morphic_conv_delete_orig', val ? '1' : '0');
    };

    if (scanCb) scanCb.addEventListener('change', () => syncFrom(scanCb));
    if (bulkCb) bulkCb.addEventListener('change', () => syncFrom(bulkCb));
}

async function restoreActiveConversionJob() {
    try {
        const res = await fetch('/api/converter/active');
        if (!res.ok) return;
        const data = await res.json();
        const active = data?.active;
        if (!active || !active.id) return;

        currentConvertJobId = active.id;
        const batchBtn = document.getElementById('convBatchBtn');
        if (batchBtn) batchBtn.disabled = true;
        const progressCard = document.getElementById('convProgress');
        if (progressCard) progressCard.style.display = 'block';

        updateConvertProgress(active);
        startConvertPolling(active.id);
    } catch (err) {
        console.error('Failed to check active conversion job:', err);
    }
}

function startConvertPolling(jobId) {
    stopConvertPolling();
    convertPollTimer = setInterval(() => {
        if (currentConvertJobId === jobId) {
            pollConvertProgress(jobId);
        }
    }, 1500);
}

function stopConvertPolling() {
    if (convertPollTimer) {
        clearInterval(convertPollTimer);
        convertPollTimer = null;
    }
}

async function pollConvertProgress(jobId) {
    if (!jobId) return;
    try {
        const res = await fetch(`/api/converter/progress/${jobId}`);
        if (res.status === 404) {
            stopConvertPolling();
            currentConvertJobId = null;
            const progressCard = document.getElementById('convProgress');
            if (progressCard) progressCard.style.display = 'none';
            const batchBtn = document.getElementById('convBatchBtn');
            if (batchBtn) batchBtn.disabled = false;
            return;
        }
        if (!res.ok) return;
        const data = await res.json();
        if (currentConvertJobId !== jobId) return;

        if (data.status === 'done') {
            stopConvertPolling();
            finishConversion(data);
        } else if (data.status === 'cancelled') {
            stopConvertPolling();
            cancelConversionUI();
        } else if (data.status === 'running') {
            updateConvertProgress(data);
        }
    } catch (err) {
        console.error('Error polling converter progress:', err);
    }
}

async function loadFormats() {
    try {
        const res = await fetch('/api/converter/formats');
        if (res.ok) {
            formatsData = await res.json();
            initDropdowns();
            updateHWAccelOptions();
            if (selectedFiles.size > 0) {
                populateBatchDropdowns();
            }
        }
    } catch (err) {
        console.error('Failed to load formats', err);
    }
}

function updateHWAccelOptions() {
    const sel = document.getElementById('convHWAccel');
    if (!sel || !formatsData?.hwaccels || !Array.isArray(formatsData.hwaccels)) return;
    const availableTypes = new Set(formatsData.hwaccels.map(h => (h.type || '').toLowerCase()));
    for (const opt of sel.options) {
        if (!opt.value || opt.value === 'auto') continue;
        const isAvail = availableTypes.has(opt.value.toLowerCase());
        const baseText = opt.textContent.replace(' (Available)', '').replace(' (Unavailable)', '');
        opt.textContent = isAvail ? `${baseText} (Available)` : `${baseText} (Unavailable)`;
    }
}

function initDropdowns() {
    const imageTargetSel = document.getElementById('convBatchTarget');
    const containerSel = document.getElementById('convBatchContainer');

    if (imageTargetSel) {
        const imgSet = new Set();
        if (formatsData?.image) {
            Object.values(formatsData.image).forEach(targets => {
                (targets || []).forEach(t => imgSet.add(t));
            });
        }
        const imgExts = imgSet.size > 0 ? Array.from(imgSet).sort() : defaultImageExts;
        const prev = imageTargetSel.value;
        imageTargetSel.innerHTML = imgExts.map(e => {
            const label = e.toUpperCase().replace('.', '');
            return `<option value="${e}">${label} (${e})</option>`;
        }).join('');

        if (prev && imgExts.includes(prev)) {
            imageTargetSel.value = prev;
        } else if (imgExts.includes('.webp')) {
            imageTargetSel.value = '.webp';
        } else if (imgExts.length > 0) {
            imageTargetSel.value = imgExts[0];
        }
    }

    if (containerSel) {
        const containers = formatsData?.video?.containers || defaultVideoContainers;
        const prev = containerSel.value;
        containerSel.innerHTML = containers.map(c => `<option value="${c.name}">${c.name}</option>`).join('');
        if (prev && containers.some(c => c.name === prev)) {
            containerSel.value = prev;
        }
        convOnBatchContainerChange();
    }
}

export async function convScan() {
    const folder = document.getElementById('convFolder')?.value.trim();
    if (!folder) {
        showToast('Please enter a folder path to scan', 'warning');
        return;
    }

    const filterType = document.getElementById('convFilterType')?.value || 'both';
    const includeSub = document.getElementById('convSubfolders')?.checked ?? true;
    const excludeFoldersRaw = document.getElementById('convExcludeFolders')?.value.trim() || '';
    const excludeFolders = excludeFoldersRaw ? excludeFoldersRaw.split(',').map(s => s.trim()).filter(Boolean) : [];

    const scanProgress = document.getElementById('convScanProgress');
    const scanResultsDiv = document.getElementById('convResults');
    const scanBtn = document.getElementById('convScanBtn');
    const elapsedEl = document.getElementById('convScanElapsed');

    if (scanProgress) scanProgress.style.display = 'block';
    if (scanResultsDiv) scanResultsDiv.style.display = 'none';
    if (scanBtn) scanBtn.disabled = true;

    const startTime = Date.now();
    const scanTimer = setInterval(() => {
        if (elapsedEl) {
            elapsedEl.textContent = `${Math.floor((Date.now() - startTime) / 1000)}s`;
        }
    }, 250);

    try {
        const res = await fetch('/api/converter/scan', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
                folder: folder,
                include_subfolders: includeSub,
                filter_type: filterType,
                exclude_folders: excludeFolders
            })
        });

        if (!res.ok) {
            const errData = await res.json();
            throw new Error(errData.error?.message || 'Scan failed');
        }

        const data = await res.json();
        scanResults = data.files || [];
        selectedExts.clear(); // Reset to show all by default
        renderScanResults(data);
        if (scanResultsDiv) scanResultsDiv.style.display = 'block';
    } catch (err) {
        showToast(err.message, 'error');
    } finally {
        clearInterval(scanTimer);
        if (scanProgress) scanProgress.style.display = 'none';
        if (scanBtn) scanBtn.disabled = false;
    }
}

export function convSortResults(sortBy) {
    currentSortBy = sortBy;
    if (!scanResults || scanResults.length === 0) {
        renderTableRows();
        return;
    }

    scanResults.sort((a, b) => {
        const nameA = (a.name || a.filename || '').toLowerCase();
        const nameB = (b.name || b.filename || '').toLowerCase();
        if (sortBy === 'name') {
            return nameA.localeCompare(nameB);
        } else if (sortBy === 'type') {
            const extA = (a.ext || '').toLowerCase();
            const extB = (b.ext || '').toLowerCase();
            return extA.localeCompare(extB);
        } else if (sortBy === 'size') {
            return (b.size || 0) - (a.size || 0);
        }
        return 0;
    });

    renderTableRows();
}

function renderScanResults(data) {
    const summary = document.getElementById('convSummary');
    const totalCount = data.total_count || data.total || scanResults.length;
    const totalSize = data.total_size_formatted || (data.total_size ? formatFileSize(data.total_size) : '0 B');

    if (summary) {
        summary.innerHTML = `
            <div style="font-size:13px;color:var(--text-dim);margin-bottom:8px;">
                Found <strong>${totalCount}</strong> file(s) (<strong>${totalSize}</strong>).
                Filter by extension or select files below to batch convert.
                <span style="opacity:0.85;">Tip: Click a row or checkbox, then Ctrl+Click (or Shift+Click) another to select everything in between.</span>
            </div>
        `;
    }

    conversionResults.clear();
    const batchSummary = document.getElementById('convBatchSummary');
    if (batchSummary) {
        batchSummary.style.display = 'none';
        batchSummary.innerHTML = '';
    }

    renderExtFilterChips();
    selectedFiles.clear();
    lastSelectedPath = null;
    lastSelectedState = true;
    convSortResults(currentSortBy);
    updateBulkBar();
}

function renderExtFilterChips() {
    const filterBar = document.getElementById('convExtFilters');
    if (!filterBar) return;

    const extCounts = {};
    scanResults.forEach(f => {
        const ext = (f.ext || '').toLowerCase();
        if (ext) extCounts[ext] = (extCounts[ext] || 0) + 1;
    });

    const exts = Object.keys(extCounts).sort();
    if (exts.length <= 1) {
        filterBar.innerHTML = '';
        return;
    }

    const isAll = selectedExts.size === 0;
    let chipsHtml = `
        <span style="font-size:12px;color:var(--text-dim);margin-right:4px;">Filter Ext:</span>
        <button class="badge ${isAll ? 'badge-primary' : 'badge-ghost'}" style="cursor:pointer;padding:4px 8px;" onclick="convToggleExtFilter('ALL')">
            All (${scanResults.length})
        </button>
    `;

    exts.forEach(ext => {
        const isActive = selectedExts.has(ext);
        chipsHtml += `
            <button class="badge ${isActive ? 'badge-primary' : 'badge-ghost'}" style="cursor:pointer;padding:4px 8px;" onclick="convToggleExtFilter('${ext}')">
                ${ext} (${extCounts[ext]})
            </button>
        `;
    });

    filterBar.innerHTML = chipsHtml;
}

export function convToggleExtFilter(ext) {
    if (ext === 'ALL') {
        selectedExts.clear();
    } else {
        if (selectedExts.has(ext)) {
            selectedExts.delete(ext);
        } else {
            selectedExts.add(ext);
        }
    }
    renderExtFilterChips();
    renderTableRows();
}

function getVisibleFiles() {
    if (selectedExts.size === 0) return scanResults;
    return scanResults.filter(f => selectedExts.has((f.ext || '').toLowerCase()));
}

function bindTableSelectionEvents() {
    const tableDiv = document.getElementById('convFileTable');
    if (!tableDiv || tableDiv.dataset.selectionBound === '1') return;
    tableDiv.dataset.selectionBound = '1';

    tableDiv.addEventListener('mousedown', (e) => {
        if (!(e.ctrlKey || e.metaKey || e.shiftKey)) return;
        const row = e.target.closest('tbody tr[data-path]');
        if (!row) return;
        if (e.target.closest('button, a, select, input')) return;
        // Prevent browser text selection (Shift+Click) and Firefox table-cell selection (Ctrl+Click)
        e.preventDefault();
    });

    tableDiv.addEventListener('click', (e) => {
        if (e.target.closest('thead')) return;
        if (e.target.closest('button, a, select')) return;

        const row = e.target.closest('tbody tr[data-path]');
        if (!row) return;

        const path = row.getAttribute('data-path');
        if (!path) return;

        const isRangeModifier = e.ctrlKey || e.metaKey || e.shiftKey;
        const isCheckbox = Boolean(e.target.closest('.conv-file-cb'));
        if (!isRangeModifier) {
            const previewTarget = e.target.closest('.conv-preview-trigger');
            if (previewTarget) {
                const previewPath = previewTarget.getAttribute('data-dest') || path;
                openPreview(previewPath);
                return;
            }
        } else {
            // Do not call preventDefault() on native checkboxes, or the browser reverts .checked after click finishes
            if (!isCheckbox) e.preventDefault();
            window.getSelection()?.removeAllRanges();
        }

        const nextState = !selectedFiles.has(path);
        applyRowSelection(path, nextState, isRangeModifier);
    });

    tableDiv.addEventListener('change', (e) => {
        const cb = e.target.closest('.conv-file-cb');
        if (!cb) return;
        const row = cb.closest('tr[data-path]');
        const path = row ? row.getAttribute('data-path') : cb.getAttribute('data-path');
        if (!path) return;

        // Handle synthetic/programmatic change events not routed through click
        if (selectedFiles.has(path) !== cb.checked) {
            applyRowSelection(path, cb.checked, false);
        }
    });
}

function buildResultCellsHtml(res, initialSizeStr) {
    if (res.status === 'ok') {
        const origBytes = res.original_size || 0;
        const newBytes = res.new_size || 0;
        const origFmt = res.original_size_fmt || formatFileSize(origBytes);
        const newFmt = res.new_size_fmt || formatFileSize(newBytes);
        let pctBadge = '';
        if (origBytes > 0 && newBytes > 0) {
            const diff = origBytes - newBytes;
            const pct = Math.round((diff / origBytes) * 100);
            if (diff > 0) {
                pctBadge = `<span class="badge badge-success" style="font-size:11px;margin-left:4px;">-${pct}%</span>`;
            } else if (diff < 0) {
                pctBadge = `<span class="badge badge-warning" style="font-size:11px;margin-left:4px;">+${Math.abs(pct)}%</span>`;
            } else {
                pctBadge = `<span class="badge badge-ghost" style="font-size:11px;margin-left:4px;">0%</span>`;
            }
        }

        let trashNoteHtml = '';
        let statusHtml = `<span class="badge badge-success">✓ Done</span>`;
        if (res.delete_error) {
            statusHtml = `<span class="badge badge-warning" title="${escapeHtml(res.delete_error)}">⚠ Done · Kept</span>`;
            trashNoteHtml = `
                <div style="font-size:11px;color:var(--accent-warning);margin-top:2px;max-width:260px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;" title="${escapeHtml(res.delete_error)}">
                    Trash failed: ${escapeHtml(res.delete_error)}
                </div>
            `;
        } else if (res.source_deleted) {
            statusHtml = `<span class="badge badge-success">✓ Done · Trashed</span>`;
        }

        const sizeHtml = `<span>${origFmt} → <strong>${newFmt}</strong> ${pctBadge}</span>${trashNoteHtml}`;
        const safeDest = escapeHtml(res.destination || res.source);
        const compareOrig = (res.source_deleted && res.trash_path) ? res.trash_path : res.source;
        const safeSrc = escapeHtml(compareOrig);
        const actionsHtml = `
            <button class="btn btn-ghost btn-sm" onclick="openPreview(this.getAttribute('data-dest'))" data-dest="${safeDest}" title="Preview converted file">👁️ Converted</button>
            ${res.destination ? `<button class="btn btn-ghost btn-sm" onclick="openCompareModal(this.getAttribute('data-src'), this.getAttribute('data-dest'))" data-src="${safeSrc}" data-dest="${safeDest}" title="Compare original vs converted">🔍 Compare</button>` : ''}
        `;
        return { statusHtml, sizeHtml, actionsHtml };
    }

    const errText = res.error || 'Conversion failed';
    return {
        statusHtml: `<span class="badge badge-danger">✕ Failed</span>`,
        sizeHtml: `
            <span>${escapeHtml(initialSizeStr)}</span>
            <div style="font-size:11px;color:var(--danger);margin-top:2px;max-width:240px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;" title="${escapeHtml(errText)}">
                ${escapeHtml(errText)}
            </div>
        `,
        actionsHtml: `
            <button class="btn btn-warning btn-sm" onclick="convConvertRow(this.closest('tr').getAttribute('data-path'))" title="Retry conversion">🔄 Retry</button>
            <button class="btn btn-ghost btn-sm" onclick="openPreview(this.closest('tr').getAttribute('data-path'))" title="Preview file">👁️ View</button>
        `
    };
}

function renderTableRows() {
    const tableDiv = document.getElementById('convFileTable');
    if (!tableDiv) return;
    bindTableSelectionEvents();

    const visibleFiles = getVisibleFiles();
    if (!visibleFiles || visibleFiles.length === 0) {
        tableDiv.innerHTML = `
            <div style="padding:32px;text-align:center;color:var(--text-dim);font-size:14px;">
                No convertible media files found in this folder.
            </div>
        `;
        syncSelectAllCheckbox([]);
        return;
    }

    let html = `
        <table class="data-table conv-file-table">
            <thead>
                <tr>
                    <th style="width:36px;"><input type="checkbox" id="convSelectAll" onchange="convToggleSelectAll(this.checked)" aria-label="Select all visible files" /></th>
                    <th style="width:48px;">Preview</th>
                    <th>File</th>
                    <th>Extension</th>
                    <th>Size</th>
                    <th>Status</th>
                    <th>Actions</th>
                </tr>
            </thead>
            <tbody>
    `;

    visibleFiles.forEach((file) => {
        const isSelected = selectedFiles.has(file.path);
        const isChecked = isSelected ? 'checked' : '';
        const rawName = file.name || file.filename || file.path.split(/[/\\]/).pop();
        const displayName = showFullPaths ? file.path : rawName;
        const initialSizeStr = file.size_formatted || formatFileSize(file.size || 0);

        let sizeHtml = `<span>${initialSizeStr}</span>`;
        let statusHtml = `<span class="badge" style="background:var(--surface3);color:var(--text-dim);">Ready</span>`;
        let actionsHtml = `
            <button class="btn btn-ghost btn-sm" onclick="openPreview(this.closest('tr').getAttribute('data-path'))" title="Preview file">👁️ View</button>
            <button class="btn btn-primary btn-sm" onclick="convConvertRow(this.closest('tr').getAttribute('data-path'))" title="Convert this file">🔄 Convert</button>
        `;

        if (conversionResults.has(file.path)) {
            const res = conversionResults.get(file.path);
            const fallbackSize = file.size_formatted || formatFileSize(res.original_size || file.size || 0);
            const cells = buildResultCellsHtml(res, fallbackSize);
            statusHtml = cells.statusHtml;
            sizeHtml = cells.sizeHtml;
            actionsHtml = cells.actionsHtml;
        }

        let previewPath = file.path;
        if (conversionResults.has(file.path)) {
            const res = conversionResults.get(file.path);
            if (res.status === 'ok' && res.destination) {
                previewPath = res.destination;
            }
        }

        const safePath = escapeHtml(file.path);
        const destAttr = previewPath !== file.path ? `data-dest="${escapeHtml(previewPath)}"` : '';

        html += `
            <tr data-path="${safePath}" class="${isSelected ? 'selected' : ''}">
                <td><input type="checkbox" class="conv-file-cb" data-path="${safePath}" ${isChecked} aria-label="Select ${escapeHtml(rawName)}" /></td>
                <td>
                    <img class="trash-thumb conv-preview-trigger"
                         src="/api/thumbnail?path=${encodeURIComponent(previewPath)}"
                         alt="Thumbnail"
                         loading="lazy"
                         ${destAttr}
                         onerror="this.onerror=null;this.src='data:image/svg+xml;utf8,<svg xmlns=\\'http://www.w3.org/2000/svg\\' width=\\'44\\' height=\\'44\\' viewBox=\\'0 0 24 24\\' fill=\\'none\\' stroke=\\'%238b949e\\' stroke-width=\\'2\\' stroke-linecap=\\'round\\' stroke-linejoin=\\'round\\'><rect width=\\'18\\' height=\\'18\\' x=\\'3\\' y=\\'3\\' rx=\\'2\\'/><circle cx=\\'9\\' cy=\\'9\\' r=\\'2\\'/><path d=\\'m21 15-3.086-3.086a2 2 0 0 0-2.828 0L6 21\\'/></svg>';"
                         style="cursor:pointer;"
                         title="${previewPath !== file.path ? 'Preview converted file' : 'Preview original'}" />
                </td>
                <td>
                    <span class="conv-file-name conv-preview-trigger" style="cursor:pointer;font-weight:600;" title="${safePath}">
                        ${escapeHtml(displayName)}
                    </span>
                </td>
                <td><span class="badge badge-info">${escapeHtml(file.ext)}</span></td>
                <td class="conv-size-cell">${sizeHtml}</td>
                <td class="conv-status-cell">${statusHtml}</td>
                <td class="conv-actions-cell">${actionsHtml}</td>
            </tr>
        `;
    });

    html += `</tbody></table>`;
    tableDiv.innerHTML = html;

    syncSelectAllCheckbox(visibleFiles);
}

function syncSelectAllCheckbox(visibleFiles) {
    const selectAll = document.getElementById('convSelectAll');
    if (!selectAll) return;

    const total = visibleFiles.length;
    if (total === 0) {
        selectAll.checked = false;
        selectAll.indeterminate = false;
        return;
    }

    let selectedVisibleCount = 0;
    for (const f of visibleFiles) {
        if (selectedFiles.has(f.path)) selectedVisibleCount++;
    }
    selectAll.checked = selectedVisibleCount === total;
    selectAll.indeterminate = selectedVisibleCount > 0 && selectedVisibleCount < total;
}

function syncSelectionUI() {
    const tableDiv = document.getElementById('convFileTable');
    if (tableDiv) {
        tableDiv.querySelectorAll('tbody tr[data-path]').forEach(row => {
            const path = row.getAttribute('data-path');
            const isSelected = selectedFiles.has(path);
            row.classList.toggle('selected', isSelected);
            const cb = row.querySelector('.conv-file-cb');
            if (cb && cb.checked !== isSelected) {
                cb.checked = isSelected;
            }
        });
    }
    syncSelectAllCheckbox(getVisibleFiles());
    updateBulkBar();
}

function applyRowSelection(path, checked, isRangeModifier) {
    if (!path) return;
    const visibleFiles = getVisibleFiles();

    if (isRangeModifier && lastSelectedPath) {
        const anchorIdx = visibleFiles.findIndex(f => f.path === lastSelectedPath);
        const targetIdx = visibleFiles.findIndex(f => f.path === path);

        if (anchorIdx !== -1 && targetIdx !== -1) {
            const start = Math.min(anchorIdx, targetIdx);
            const end = Math.max(anchorIdx, targetIdx);
            for (let i = start; i <= end; i++) {
                if (lastSelectedState) {
                    selectedFiles.add(visibleFiles[i].path);
                } else {
                    selectedFiles.delete(visibleFiles[i].path);
                }
            }
            syncSelectionUI();
            return;
        }
    }

    if (checked) {
        selectedFiles.add(path);
    } else {
        selectedFiles.delete(path);
    }
    lastSelectedPath = path;
    lastSelectedState = Boolean(checked);
    syncSelectionUI();
}

export function convToggleSelectAll(checked) {
    const visibleFiles = getVisibleFiles();
    visibleFiles.forEach(f => {
        if (checked) {
            selectedFiles.add(f.path);
        } else {
            selectedFiles.delete(f.path);
        }
    });
    lastSelectedPath = null;
    lastSelectedState = true;
    syncSelectionUI();
}

export function convToggleSelectFile(path, checked, event = null) {
    const isRangeModifier = Boolean(event && (event.ctrlKey || event.metaKey || event.shiftKey));
    applyRowSelection(path, checked, isRangeModifier);
}

export function toggleFullPaths() {
    showFullPaths = !showFullPaths;
    renderTableRows();
}

function updateBulkBar() {
    const bulkBar = document.getElementById('convBulkBar');
    const bulkCount = document.getElementById('convBulkCount');
    if (!bulkBar || !bulkCount) return;

    const count = selectedFiles.size;
    bulkCount.textContent = count;
    bulkBar.style.display = count > 0 ? 'flex' : 'none';

    if (count > 0) {
        populateBatchDropdowns();
    }
}

function populateBatchDropdowns() {
    const videoDropdowns = document.getElementById('convVideoDropdowns');
    const imageDropdown = document.getElementById('convImageDropdown');
    const containerSel = document.getElementById('convBatchContainer');
    const codecSel = document.getElementById('convBatchCodec');
    const extSel = document.getElementById('convBatchExt');
    const imageTargetSel = document.getElementById('convBatchTarget');

    let hasVideo = false;
    let hasImage = false;

    selectedFiles.forEach(path => {
        const fileObj = scanResults.find(f => f.path === path);
        if (fileObj && fileObj.type) {
            if (fileObj.type === 'video') hasVideo = true;
            else hasImage = true;
        } else {
            const ext = '.' + path.split(/[/\\]/).pop().split('.').pop().toLowerCase();
            const vidExts = ['.mp4', '.mov', '.avi', '.mkv', '.webm', '.m4v', '.flv', '.wmv', '.ts', '.mpg', '.mpeg', '.3gp'];
            if (vidExts.includes(ext)) {
                hasVideo = true;
            } else {
                hasImage = true;
            }
        }
    });

    if (videoDropdowns) videoDropdowns.style.display = hasVideo ? 'flex' : 'none';
    if (imageDropdown) imageDropdown.style.display = hasImage ? 'flex' : 'none';

    // Populate video dropdowns
    const containers = formatsData?.video?.containers || defaultVideoContainers;
    if (hasVideo && containerSel) {
        if (!containerSel.innerHTML || containerSel.children.length === 0 || containerSel.querySelector('option[disabled]')) {
            containerSel.innerHTML = containers.map(c => `<option value="${c.name}">${c.name}</option>`).join('');
            convOnBatchContainerChange();
        }
    }

    // Populate image dropdown
    if (hasImage && imageTargetSel) {
        const selectedImageFiles = scanResults.filter(f => selectedFiles.has(f.path) && f.type === 'image');
        const targetSet = new Set();
        selectedImageFiles.forEach(f => {
            if (f.targets && Array.isArray(f.targets)) {
                f.targets.forEach(t => targetSet.add(t));
            }
        });

        let imgExts = [];
        if (targetSet.size > 0) {
            imgExts = Array.from(targetSet).sort();
        } else if (formatsData?.image) {
            const set = new Set();
            Object.values(formatsData.image).forEach(targets => {
                (targets || []).forEach(t => set.add(t));
            });
            imgExts = Array.from(set).sort();
        }
        if (imgExts.length === 0) {
            imgExts = defaultImageExts;
        }

        const prev = imageTargetSel.value;
        imageTargetSel.innerHTML = imgExts.map(e => {
            const label = e.toUpperCase().replace('.', '');
            return `<option value="${e}">${label} (${e})</option>`;
        }).join('');

        if (prev && imgExts.includes(prev)) {
            imageTargetSel.value = prev;
        } else if (imgExts.includes('.webp')) {
            imageTargetSel.value = '.webp';
        } else if (imgExts.length > 0) {
            imageTargetSel.value = imgExts[0];
        }
    }
}

export function convOnBatchContainerChange() {
    const containerSel = document.getElementById('convBatchContainer');
    const codecSel = document.getElementById('convBatchCodec');
    const extSel = document.getElementById('convBatchExt');
    if (!containerSel || !codecSel || !extSel) return;

    const containers = formatsData?.video?.containers || defaultVideoContainers;
    const containerName = containerSel.value;
    const container = containers.find(c => c.name === containerName) || containers[0];
    if (!container) return;

    const prevCodec = codecSel.value;
    const prevExt = extSel.value;

    codecSel.innerHTML = container.codecs.map(cd => {
        const label = codecDisplayNames[cd.toLowerCase()] || cd.toUpperCase();
        return `<option value="${cd}">${label}</option>`;
    }).join('');
    if (prevCodec && container.codecs.includes(prevCodec)) {
        codecSel.value = prevCodec;
    }

    extSel.innerHTML = container.extensions.map(ext => `<option value="${ext}">${ext}</option>`).join('');
    if (prevExt && container.extensions.includes(prevExt)) {
        extSel.value = prevExt;
    }
}

export async function convConvertBatch() {
    if (selectedFiles.size === 0) return;
    await convConvertFiles(Array.from(selectedFiles));
}

export async function convConvertRow(filePath) {
    if (!filePath) return;
    await convConvertFiles([filePath]);
}

async function convConvertFiles(fileList) {
    if (!fileList || fileList.length === 0) return;
    if (currentConvertJobId) {
        showToast('A conversion job is already running', 'warning');
        return;
    }

    conversionResults.clear();
    const batchSummary = document.getElementById('convBatchSummary');
    if (batchSummary) {
        batchSummary.style.display = 'none';
        batchSummary.innerHTML = '';
    }

    const hwaccel = document.getElementById('convHWAccel')?.value || 'auto';
    const deleteOriginal = Boolean(
        document.getElementById('convBulkDeleteOrig')?.checked ??
        document.getElementById('convDeleteOrig')?.checked
    );

    const codecSel = document.getElementById('convBatchCodec');
    const extSel = document.getElementById('convBatchExt');
    const imageTargetSel = document.getElementById('convBatchTarget');

    let hasVideo = false;
    let hasImage = false;
    fileList.forEach(path => {
        const fileObj = scanResults.find(f => f.path === path);
        if (fileObj && fileObj.type) {
            if (fileObj.type === 'video') hasVideo = true;
            else hasImage = true;
        } else {
            const ext = '.' + path.split(/[/\\]/).pop().split('.').pop().toLowerCase();
            const vidExts = ['.mp4', '.mov', '.avi', '.mkv', '.webm', '.m4v', '.flv', '.wmv', '.ts', '.mpg', '.mpeg', '.3gp'];
            if (vidExts.includes(ext)) hasVideo = true;
            else hasImage = true;
        }
    });

    let targetExt = '';
    let imageTargetExt = '';
    let videoTargetExt = '';
    let codec = '';

    if (hasVideo) {
        videoTargetExt = (extSel && extSel.value) ? extSel.value : '.mp4';
        codec = (codecSel && codecSel.value) ? codecSel.value : 'h264';
        targetExt = videoTargetExt;
    }
    if (hasImage) {
        imageTargetExt = (imageTargetSel && imageTargetSel.value) ? imageTargetSel.value : '.webp';
        if (!targetExt) targetExt = imageTargetExt;
    }

    const batchBtn = document.getElementById('convBatchBtn');
    if (batchBtn) batchBtn.disabled = true;

    const progressCard = document.getElementById('convProgress');
    if (progressCard) progressCard.style.display = 'block';

    try {
        const res = await fetch('/api/converter/convert', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
                files: fileList,
                target_ext: targetExt,
                image_target_ext: imageTargetExt,
                video_target_ext: videoTargetExt,
                codec: codec,
                hwaccel: hwaccel,
                delete_original: deleteOriginal
            })
        });

        if (!res.ok) {
            const errData = await res.json().catch(() => ({}));
            const msg = errData.error?.message || 'Conversion start failed';
            if (res.status === 409) {
                showToast(msg, 'warning');
                await restoreActiveConversionJob();
                if (!currentConvertJobId) {
                    if (progressCard) progressCard.style.display = 'none';
                    if (batchBtn) batchBtn.disabled = false;
                }
                return;
            }
            throw new Error(msg);
        }

        const data = await res.json();
        currentConvertJobId = data.job_id;
        startConvertPolling(currentConvertJobId);
        showToast(`Converting ${fileList.length} file(s)...`, 'info');
    } catch (err) {
        showToast(err.message, 'error');
        if (!currentConvertJobId) {
            if (progressCard) progressCard.style.display = 'none';
            if (batchBtn) batchBtn.disabled = false;
        }
    }
}

export async function convStopConvert() {
    if (!currentConvertJobId) return;
    try {
        await fetch(`/api/converter/progress/${currentConvertJobId}/cancel`, { method: 'POST' });
        showToast('Cancelling conversion...', 'warning');
    } catch (err) {
        console.error(err);
    }
}

export async function convDeleteBatch() {
    if (selectedFiles.size === 0) return;
    if (!confirm(`Are you sure you want to move ${selectedFiles.size} selected file(s) to Safe Trash?`)) return;

    try {
        const res = await fetch('/api/converter/delete', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ files: Array.from(selectedFiles) })
        });

        if (!res.ok) throw new Error('Deletion request failed');
        const data = await res.json();
        const results = data.results || [];
        const failed = results.filter(r => r.status !== 'deleted');
        const deletedCount = results.length - failed.length;

        if (failed.length > 0) {
            showToast(`Moved ${deletedCount} file(s) to Safe Trash, but ${failed.length} failed.`, 'warning');
        } else {
            showToast(`Moved ${deletedCount} file(s) to Safe Trash (Freed: ${data.total_freed_formatted || '0 B'})`, 'success');
        }
        convScan();
    } catch (err) {
        showToast(err.message, 'error');
    }
}

function findRowByPath(tableDiv, filePath) {
    if (!tableDiv || !filePath) return null;
    const normalizedTarget = filePath.replace(/\\/g, '/').toLowerCase();
    const rows = tableDiv.querySelectorAll('tr[data-path]');
    for (const r of rows) {
        const p = r.getAttribute('data-path') || '';
        if (p === filePath || p.replace(/\\/g, '/').toLowerCase() === normalizedTarget) {
            return r;
        }
    }
    return null;
}

function updateConvertProgress(payload) {
    const bar = document.getElementById('convProgressBar');
    const pct = document.getElementById('convProgressPct');
    const msg = document.getElementById('convProgressMsg');

    const progress = Math.round((payload.progress || 0) * 100);
    if (bar) bar.style.width = `${progress}%`;
    if (pct) pct.textContent = `${progress}%`;
    if (msg) {
        const fileName = payload.current_file ? payload.current_file.split(/[/\\]/).pop() : '';
        const countSuffix = payload.total ? ` (${payload.completed || 0}/${payload.total})` : '';
        msg.textContent = (fileName ? `Converting: ${fileName}` : 'Converting...') + countSuffix;
    }

    const tableDiv = document.getElementById('convFileTable');

    // Mark current active file row as converting
    if (payload.current_file && tableDiv) {
        const activeRow = findRowByPath(tableDiv, payload.current_file);
        if (activeRow) {
            const statusCell = activeRow.querySelector('.conv-status-cell');
            if (statusCell && !conversionResults.has(payload.current_file)) {
                statusCell.innerHTML = `<span class="badge badge-info">⏳ Converting…</span>`;
            }
        }
    }

    // Update table rows dynamically
    if (payload.results && Array.isArray(payload.results)) {
        let selectionChanged = false;
        payload.results.forEach(res => {
            conversionResults.set(res.source, res);
            if (res.status === 'ok' && res.source_deleted && selectedFiles.delete(res.source)) {
                selectionChanged = true;
            }

            const row = findRowByPath(tableDiv, res.source);
            if (row) {
                const statusCell = row.querySelector('.conv-status-cell');
                const sizeCell = row.querySelector('.conv-size-cell');
                const actionCell = row.querySelector('.conv-actions-cell');
                if (res.status === 'ok' && res.source_deleted) {
                    const cb = row.querySelector('input[type="checkbox"]');
                    if (cb) cb.checked = false;
                }

                const fallbackSize = sizeCell?.querySelector('span')?.textContent || sizeCell?.textContent || '';
                const cells = buildResultCellsHtml(res, fallbackSize);
                if (statusCell) statusCell.innerHTML = cells.statusHtml;
                if (sizeCell) sizeCell.innerHTML = cells.sizeHtml;
                if (actionCell) actionCell.innerHTML = cells.actionsHtml;

                // Update thumbnail image and preview triggers to point to the newly converted file
                if (res.status === 'ok' && res.destination) {
                    const safeDest = res.destination;
                    const thumbImg = row.querySelector('img.trash-thumb');
                    if (thumbImg) {
                        thumbImg.src = `/api/thumbnail?path=${encodeURIComponent(res.destination)}`;
                        thumbImg.classList.add('conv-preview-trigger');
                        thumbImg.removeAttribute('onclick');
                        thumbImg.setAttribute('data-dest', safeDest);
                        thumbImg.title = 'Preview converted file';
                    }
                }
            }
        });
        if (selectionChanged) {
            updateBulkBar();
        }
    }
}

function finishConversion(payload) {
    const progressCard = document.getElementById('convProgress');
    if (progressCard) {
        setTimeout(() => { progressCard.style.display = 'none'; }, 1000);
    }
    const batchBtn = document.getElementById('convBatchBtn');
    if (batchBtn) batchBtn.disabled = false;
    currentConvertJobId = null;

    updateConvertProgress(payload);

    // Calculate batch summary stats
    let okCount = 0;
    let errCount = 0;
    let trashedCount = 0;
    let trashErrCount = 0;
    let totalOrigBytes = 0;
    let totalNewBytes = 0;

    const allResults = Array.from(conversionResults.values());
    if (allResults.length > 0) {
        allResults.forEach(r => {
            if (r.status === 'ok') {
                okCount++;
                totalOrigBytes += (r.original_size || 0);
                totalNewBytes += (r.new_size || 0);
                if (r.source_deleted) trashedCount++;
                else if (r.delete_error) trashErrCount++;
            } else if (r.status === 'error') {
                errCount++;
            }
        });

        const batchSummary = document.getElementById('convBatchSummary');
        if (batchSummary) {
            batchSummary.style.display = 'block';
            const freedBytes = totalOrigBytes - totalNewBytes;
            const freedFmt = formatFileSize(Math.abs(freedBytes));
            const pct = totalOrigBytes > 0 ? Math.round((freedBytes / totalOrigBytes) * 100) : 0;
            const isSaved = freedBytes >= 0;

            batchSummary.innerHTML = `
                <div class="card" style="background:var(--surface2);border:1px solid var(--border);padding:14px 18px;border-radius:var(--radius-md);">
                    <div style="display:flex;align-items:center;justify-content:space-between;flex-wrap:wrap;gap:14px;">
                        <div style="display:flex;align-items:center;gap:12px;">
                            <span style="font-size:24px;">${errCount === 0 && trashErrCount === 0 ? '🎉' : '⚠️'}</span>
                            <div>
                                <div style="font-weight:700;font-size:15px;color:var(--text-primary);">
                                    Conversion Complete
                                </div>
                                <div style="font-size:13px;color:var(--text-dim);margin-top:2px;">
                                    <span style="color:var(--accent-success);font-weight:600;">${okCount} succeeded</span>${trashedCount > 0 ? `, <span style="color:var(--accent-success);font-weight:600;">${trashedCount} original(s) trashed</span>` : ''}${trashErrCount > 0 ? `, <span style="color:var(--accent-warning);font-weight:600;">${trashErrCount} original(s) failed to trash</span>` : ''}${errCount > 0 ? `, <span style="color:var(--danger);font-weight:600;">${errCount} failed</span>` : ''} of ${allResults.length} file(s)
                                </div>
                            </div>
                        </div>
                        <div style="display:flex;align-items:center;gap:18px;flex-wrap:wrap;">
                            <div style="text-align:right;">
                                <div style="font-size:11px;text-transform:uppercase;color:var(--text-dim);letter-spacing:0.5px;font-weight:600;">${isSaved ? 'Freed Space' : 'Size Change'}</div>
                                <div style="font-size:16px;font-weight:700;color:${isSaved ? 'var(--accent-success)' : 'var(--accent-warning)'};">
                                    ${isSaved ? '-' : '+'}${freedFmt}
                                    <span class="badge ${isSaved ? 'badge-success' : 'badge-warning'}" style="font-size:12px;vertical-align:middle;margin-left:4px;">
                                        ${isSaved ? '-' : '+'}${Math.abs(pct)}%
                                    </span>
                                </div>
                            </div>
                            <div style="border-left:1px solid var(--border);height:32px;"></div>
                            <div style="text-align:right;">
                                <div style="font-size:11px;text-transform:uppercase;color:var(--text-dim);letter-spacing:0.5px;font-weight:600;">Original → Converted</div>
                                <div style="font-size:13px;color:var(--text-secondary);font-weight:500;">
                                    ${formatFileSize(totalOrigBytes)} → ${formatFileSize(totalNewBytes)}
                                </div>
                            </div>
                        </div>
                    </div>
                </div>
            `;
        }
    }

    if (errCount > 0 || trashErrCount > 0) {
        const parts = [`${okCount} converted`];
        if (errCount > 0) parts.push(`${errCount} failed`);
        if (trashErrCount > 0) parts.push(`${trashErrCount} original(s) failed to move to Safe Trash`);
        showToast(`Conversion finished with warnings: ${parts.join(', ')}`, 'warning');
    } else {
        showToast('Batch conversion complete!', 'success');
    }
}

function cancelConversionUI() {
    const progressCard = document.getElementById('convProgress');
    if (progressCard) progressCard.style.display = 'none';
    const batchBtn = document.getElementById('convBatchBtn');
    if (batchBtn) batchBtn.disabled = false;
    currentConvertJobId = null;
    showToast('Conversion cancelled', 'warning');
}
