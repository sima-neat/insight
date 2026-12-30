// --- drawing.js ---
// Modular drawing functions based on metadata type, scaled to match canvas display size

const CANVAS_FONT_FAMILY = '"Roboto Condensed", "Arial Narrow", "Segoe UI", Arial, sans-serif';
const FONT = `14px ${CANVAS_FONT_FAMILY}`;
const FONT_LARGE = `16px ${CANVAS_FONT_FAMILY}`;
// Colors come from metadata-colors.js, loaded before this file. The fallback allocator
// serves callers that pass no drawContext.colorAllocator, such as tests. It is created
// lazily so this file still loads on its own (rleMask.test.js does that).
let fallbackColorAllocator = null;

function colorAllocatorFrom(drawContext) {
  if (drawContext.colorAllocator) return drawContext.colorAllocator;
  const api = window.metadataColors;
  if (!api) return null;
  if (!fallbackColorAllocator) fallbackColorAllocator = api.createColorAllocator();
  return fallbackColorAllocator;
}

// Style entries come from the settings object lists; keyed by label, `default` covers
// every unlisted label. Object.create(null) keeps a label like "__proto__" from touching
// the prototype; Object.keys/`in` behave the same as on a plain object either way.
function styleLookup(entries) {
  const byLabel = Object.create(null);
  (entries || []).forEach((entry) => {
    if (entry && typeof entry.label === "string") byLabel[entry.label] = entry;
  });
  return byLabel;
}

function overridesFrom(styles) {
  const overrides = Object.create(null);
  Object.keys(styles).forEach((label) => {
    if (typeof styles[label].color === "string") overrides[label] = styles[label].color;
  });
  return overrides;
}

// The settings' global line width; 3 px when they carry none (an older cached resolver).
function lineWidthFrom(settings) {
  const width = Number(settings?.general?.lineWidth);
  return Number.isFinite(width) && width > 0 ? width : 3;
}

function applyLineStyle(ctx, style, lineWidth) {
  ctx.lineWidth = style?.width || lineWidth;
  ctx.setLineDash(style?.style === "dashed" ? [6, 4] : style?.style === "dotted" ? [2, 2] : []);
}

function identityColor(drawContext, index, namespace, identity, overrides) {
  const api = window.metadataColors;
  if (!api) return "#f8fafc";
  return api.resolveColor({
    allocator: colorAllocatorFrom(drawContext),
    channelIndex: index,
    namespace,
    identity,
    overrides,
    now: drawContext.now ?? performance.now()
  });
}

const COCO_SKELETON = [
  ['nose', 'left_eye'], ['nose', 'right_eye'],
  ['left_eye', 'left_ear'], ['right_eye', 'right_ear'],
  ['nose', 'left_shoulder'], ['nose', 'right_shoulder'],
  ['left_shoulder', 'left_elbow'], ['left_elbow', 'left_wrist'],
  ['right_shoulder', 'right_elbow'], ['right_elbow', 'right_wrist'],
  ['left_shoulder', 'left_hip'], ['right_shoulder', 'right_hip'],
  ['left_hip', 'right_hip'],
  ['left_hip', 'left_knee'], ['left_knee', 'left_ankle'],
  ['right_hip', 'right_knee'], ['right_knee', 'right_ankle']
];

function poseConfidenceAlpha(confidence) {
  const value = Number.isFinite(Number(confidence)) ? Number(confidence) : 1;
  return 0.18 + 0.82 * Math.min(1, Math.max(0, value));
}


function computeScaleAndOffset(video, canvas) {
  const containerWidth = canvas.clientWidth;
  const containerHeight = canvas.clientHeight;
  const videoWidth = video.videoWidth;
  const videoHeight = video.videoHeight;

  if (!videoWidth || !videoHeight) return { scaleX: 1, scaleY: 1, offsetX: 0, offsetY: 0 };

  const videoAspect = videoWidth / videoHeight;
  const containerAspect = containerWidth / containerHeight;

  let drawWidth, drawHeight, offsetX, offsetY;

  if (containerAspect > videoAspect) {
    // container is wider than video → letterbox left/right
    drawHeight = containerHeight;
    drawWidth = videoAspect * drawHeight;
    offsetX = (containerWidth - drawWidth) / 2;
    offsetY = 0;
  } else {
    // container is taller than video → letterbox top/bottom
    drawWidth = containerWidth;
    drawHeight = drawWidth / videoAspect;
    offsetX = 0;
    offsetY = (containerHeight - drawHeight) / 2;
  }

  const scaleX = drawWidth / videoWidth;
  const scaleY = drawHeight / videoHeight;

  return { scaleX, scaleY, offsetX, offsetY };
}

function drawTrackLabel(ctx, text, x, y, color) {
  ctx.font = FONT;
  const paddingX = 4;
  const paddingY = 3;
  const metrics = ctx.measureText(text);
  const width = metrics.width + paddingX * 2;
  const height = 18;
  const labelY = Math.max(height + 2, y);

  ctx.fillStyle = "rgba(15, 23, 42, 0.82)";
  ctx.fillRect(x, labelY - height, width, height);
  ctx.fillStyle = color;
  ctx.fillText(text, x + paddingX, labelY - paddingY);
}

function resolveViewerDrawSettings(index, metadataType) {
  if (typeof window.resolveTypeSettings === "function") {
    return window.resolveTypeSettings(index, metadataType);
  }
  return {
    general: { videoSyncBufferMs: 300, metadataRetentionMs: 0, showRoi: true },
    type: {}
  };
}

function loadRoiPolygons(index) {
  try {
    const raw = localStorage.getItem(`viewerROI_${index}`);
    const polygons = raw ? JSON.parse(raw) : [];
    return Array.isArray(polygons) ? polygons : [];
  } catch (_err) {
    return [];
  }
}

function scaledRoiPoints(points, video, scale) {
  if (!Array.isArray(points)) return [];
  return points.map(p => [
    p.x * video.videoWidth * scale.scaleX + scale.offsetX,
    p.y * video.videoHeight * scale.scaleY + scale.offsetY
  ]);
}

function drawRoiPolygons(ctx, roiPolygons, video, scale, frameState) {
  if (frameState?.roiDrawn) return;
  roiPolygons.forEach(({ points, type }) => {
    const absPoints = scaledRoiPoints(points, video, scale);
    if (absPoints.length < 3) return;

    ctx.beginPath();
    ctx.moveTo(absPoints[0][0], absPoints[0][1]);
    for (let i = 1; i < absPoints.length; i += 1) {
      ctx.lineTo(absPoints[i][0], absPoints[i][1]);
    }
    ctx.closePath();
    ctx.fillStyle = type === "inclusion" ? "rgba(0,255,0,0.1)" : "rgba(255,0,0,0.1)";
    ctx.strokeStyle = type === "inclusion" ? "green" : "red";
    ctx.lineWidth = 2;
    ctx.fill();
    ctx.stroke();
  });
  if (frameState) frameState.roiDrawn = true;
}

function pointInsidePolygon(x, y, polygon, video, scale) {
  const pts = scaledRoiPoints(polygon.points, video, scale);
  if (pts.length < 3) return false;

  let inside = false;
  for (let i = 0, j = pts.length - 1; i < pts.length; j = i, i += 1) {
    const xi = pts[i][0], yi = pts[i][1];
    const xj = pts[j][0], yj = pts[j][1];
    const intersect = ((yi > y) !== (yj > y)) &&
      (x < (xj - xi) * (y - yi) / ((yj - yi) || 1e-6) + xi);
    if (intersect) inside = !inside;
  }
  return inside;
}

function isInsideAnyPolygon(x, y, polygons, video, scale) {
  return polygons.some(polygon => pointInsidePolygon(x, y, polygon, video, scale));
}

function boxCenter(box, scale) {
  const [x, y, w, h] = box;
  return {
    x: (x + w / 2) * scale.scaleX + scale.offsetX,
    y: (y + h / 2) * scale.scaleY + scale.offsetY
  };
}

function passesRoiFilter(box, roiPolygons, video, scale, applyRoiFiltering) {
  if (!applyRoiFiltering) return true;
  const inclusionPolygons = roiPolygons.filter(p => p.type === "inclusion");
  const exclusionPolygons = roiPolygons.filter(p => p.type === "exclusion");
  const center = boxCenter(box, scale);
  const insideInclusion = inclusionPolygons.length === 0 ||
    isInsideAnyPolygon(center.x, center.y, inclusionPolygons, video, scale);
  const insideExclusion = isInsideAnyPolygon(center.x, center.y, exclusionPolygons, video, scale);
  return insideInclusion && !insideExclusion;
}

function drawTrackHistoryPath(ctx, points, scale, color, alpha, lineWidth) {
  if (!Array.isArray(points) || points.length < 2) return;

  ctx.save();
  ctx.strokeStyle = color;
  ctx.lineWidth = lineWidth;
  ctx.globalAlpha = alpha;
  ctx.setLineDash([]);
  ctx.beginPath();
  points.forEach((point, pointIndex) => {
    const x = point.x * scale.scaleX + scale.offsetX;
    const y = point.y * scale.scaleY + scale.offsetY;
    if (pointIndex === 0) {
      ctx.moveTo(x, y);
    } else {
      ctx.lineTo(x, y);
    }
  });
  ctx.stroke();
  ctx.restore();
}

function updateTrackHistory(trackHistory, channelIndex, tracks, now, historySettings) {
  if (!trackHistory || !Array.isArray(tracks)) return;
  if (historySettings?.enabled === false) {
    trackHistory.forEach((_entry, key) => {
      if (Number(key.split(":")[0]) === channelIndex) trackHistory.delete(key);
    });
    return;
  }

  const rawTrailLength = Number(historySettings?.trailLength);
  const rawLostTrackTtlMs = Number(historySettings?.lostTrackTtlMs);
  const trailLength = Math.max(1, Number.isFinite(rawTrailLength) ? rawTrailLength : 10);
  const lostTrackTtlMs = Math.max(0, Number.isFinite(rawLostTrackTtlMs) ? rawLostTrackTtlMs : 2000);
  const currentKeys = new Set();

  tracks.forEach((track) => {
    if (track?.id == null || !Array.isArray(track.bbox) || track.bbox.length < 4) return;
    const [x, y, width, height] = track.bbox;
    if (![x, y, width, height].every(Number.isFinite)) return;

    const key = `${channelIndex}:${track.id}`;
    currentKeys.add(key);
    const entry = trackHistory.get(key) || { points: [] };
    entry.points = [...entry.points, { x: x + width / 2, y: y + height / 2, ts: now }].slice(-trailLength);
    entry.lastSeen = now;
    trackHistory.set(key, entry);
  });

  trackHistory.forEach((entry, key) => {
    if (Number(key.split(":")[0]) !== channelIndex) return;
    if (!currentKeys.has(key) && now - (entry.lastSeen ?? 0) > lostTrackTtlMs) {
      trackHistory.delete(key);
    }
  });
}

// An oriented box is [cx, cy, width, height, angle] in frame pixels and radians; a positive
// angle turns the box clockwise on screen. Returns its corners in drawing order, or null when
// the value is not five finite numbers.
function orientedBoxCorners(orientedBox) {
  if (!Array.isArray(orientedBox) || orientedBox.length !== 5 || !orientedBox.every(Number.isFinite)) {
    return null;
  }
  const [cx, cy, width, height, angle] = orientedBox;
  const cos = Math.cos(angle);
  const sin = Math.sin(angle);
  const [wx, wy] = [width / 2 * cos, width / 2 * sin];
  const [hx, hy] = [-height / 2 * sin, height / 2 * cos];
  return [
    [cx + wx + hx, cy + wy + hy],
    [cx + wx - hx, cy + wy - hy],
    [cx - wx - hx, cy - wy - hy],
    [cx - wx + hx, cy - wy + hy],
  ];
}

function deriveBboxFromPolygon(points) {
  let minX = Infinity, minY = Infinity, maxX = -Infinity, maxY = -Infinity;
  points.forEach(([px, py]) => {
    if (px < minX) minX = px;
    if (py < minY) minY = py;
    if (px > maxX) maxX = px;
    if (py > maxY) maxY = py;
  });
  return [minX, minY, maxX - minX, maxY - minY];
}

// Ceiling on the shared decode buffer below: 2048 * 2048 pixels is 16 MiB at 4 bytes each.
// A memory bound only. It cannot tell a full-image mask sent by mistake from a large
// legitimate one, since the schema lets a producer send at bbox resolution; that mistake is
// caught by the dropped-segment warning and the README, not by this number.
const MAX_RLE_MASK_PIXELS = 2048 * 2048;

let maskCanvas = null;
let maskPixels = null;
const droppedSegmentWarnings = new Set();

// Resizing a canvas clears it, so the guards keep an unchanged mask size from paying for a
// clear on every frame.
function sharedMaskContext(width, height) {
  if (!maskCanvas) maskCanvas = document.createElement("canvas");
  if (maskCanvas.width !== width) maskCanvas.width = width;
  if (maskCanvas.height !== height) maskCanvas.height = height;
  return maskCanvas.getContext("2d");
}

// Grows to the largest mask seen and is handed back zeroed, which is what
// decodeRleMaskAlpha expects. One buffer is enough because a segment is decoded and
// blitted before the next one is touched.
function sharedMaskPixels(total) {
  const length = total * 4;
  if (!maskPixels || maskPixels.length < length) maskPixels = new Uint8ClampedArray(length);
  else maskPixels.fill(0, 0, length);
  return maskPixels.subarray(0, length);
}

// The same segment is redrawn every animation frame, so each channel and id warns once.
// The set stops growing at 64 instead of flushing: ids come from the untrusted producer,
// and flushing would let an id warn a second time.
function warnDroppedSegment(channelIndex, id, reason) {
  const name = id ?? "<no id>";
  const key = `${channelIndex}:${name}`;
  if (droppedSegmentWarnings.has(key) || droppedSegmentWarnings.size >= 64) return;
  droppedSegmentWarnings.add(key);
  console.warn(`segmentation: channel ${channelIndex} dropped segment "${name}": ${reason}`);
}

// Runs alternate over the mask flattened column-major and the first run is background.
// Fills a zeroed buffer, leaving foreground pixels opaque black for the caller to tint.
function decodeRleMaskAlpha(pixels, counts, maskWidth, maskHeight) {
  const total = maskWidth * maskHeight;
  let pos = 0;
  let foreground = false;

  for (let i = 0; i < counts.length && pos < total; i += 1) {
    const run = Number(counts[i]);
    const end = run > 0 ? Math.min(pos + run, total) : pos;
    if (foreground) {
      for (; pos < end; pos += 1) {
        pixels[((pos % maskHeight) * maskWidth + Math.floor(pos / maskHeight)) * 4 + 3] = 255;
      }
    } else {
      pos = end;
    }
    foreground = !foreground;
  }
  return pixels;
}

window.drawStrategies = {
  "object-detection": (ctx, canvas, data, video, index, drawContext = {}) => {
    if (!data?.objects) return;

    const settings = drawContext.settings || resolveViewerDrawSettings(index, "object-detection");
    const lineWidth = lineWidthFrom(settings);
    const objectStyles = styleLookup(settings.type.objects);
    const overrides = overridesFrom(objectStyles);
    const threshold = settings.type.confidenceThreshold ?? 0;
    const showRoi = settings.general.showRoi !== false;
    const applyRoiFiltering = settings.general.applyRoiFiltering !== false;

    const roiPolygons = loadRoiPolygons(index);
    const scale = computeScaleAndOffset(video, canvas);
    const { scaleX, scaleY, offsetX, offsetY } = scale;
    if (showRoi) {
      drawRoiPolygons(ctx, roiPolygons, video, scale, drawContext.frameState);
    }
    if (settings.type.visible === false) return;

    data.objects.forEach(obj => {
      if (obj.confidence < threshold) return;

      const [x, y, w, h] = obj.bbox;
      if (!passesRoiFilter([x, y, w, h], roiPolygons, video, scale, applyRoiFiltering)) return;

      const style = objectStyles[obj.label] || objectStyles.default;
      const color = identityColor(drawContext, index, "class", obj.label, overrides);

      ctx.strokeStyle = color;
      applyLineStyle(ctx, style, lineWidth);
      ctx.font = "14px sans-serif";
      ctx.fillStyle = color;

      const corners = orientedBoxCorners(obj.oriented_bbox);
      if (corners) {
        ctx.beginPath();
        corners.forEach(([px, py]) => ctx.lineTo(px * scaleX + offsetX, py * scaleY + offsetY));
        ctx.closePath();
        ctx.stroke();
      } else {
        ctx.strokeRect(x * scaleX + offsetX, y * scaleY + offsetY, w * scaleX, h * scaleY);
      }
      const label = `${obj.label} (${Math.round(obj.confidence * 100)}%)`;
      ctx.fillText(label, (x + 2) * scaleX + offsetX, (y - 6) * scaleY + offsetY);
    });
  },


  "classification": (ctx, canvas, data, video, index, drawContext = {}) => {
    if (!data?.top_classes) return;

    const { scaleX, scaleY, offsetX, offsetY } = computeScaleAndOffset(video, canvas);

    ctx.font = FONT_LARGE;

    data.top_classes.slice(0, 3).forEach((cls, i) => {
      ctx.fillStyle = identityColor(drawContext, index, "class", cls.label);
      ctx.fillText(`${cls.label} (${Math.round(cls.confidence * 100)}%)`, 10 * scaleX + offsetX, (20 + i * 20) * scaleY + offsetY);
    });
  },

  "pose-estimation": (ctx, canvas, data, video, index, drawContext = {}) => {
    if (!data?.poses) return;

    const settings = drawContext.settings || resolveViewerDrawSettings(index, "pose-estimation");
    const showKeypoints = settings.type.showKeypoints !== false;
    const showKeypointLabels = settings.type.showKeypointLabels === true;
    const { scaleX, scaleY, offsetX, offsetY } = computeScaleAndOffset(video, canvas);
    const KEYPOINT_MIN_CONFIDENCE = 0.3;
    const BOX_PADDING = 8;

    ctx.lineWidth = lineWidthFrom(settings);
    ctx.setLineDash([]);
    ctx.font = FONT;

    data.poses.forEach(pose => {
      if (!Array.isArray(pose?.keypoints)) return;
      const color = identityColor(drawContext, index, "pose", pose.id);
      const keypoints = pose.keypoints.filter(Boolean);
      const kpMap = Object.fromEntries(keypoints.map(kp => [kp.name, kp]));
      const confident = keypoints.filter(kp => kp.confidence > KEYPOINT_MIN_CONFIDENCE);

      ctx.strokeStyle = color;
      ctx.fillStyle = color;

      COCO_SKELETON.forEach(([a, b]) => {
        const kpA = kpMap[a], kpB = kpMap[b];
        const confidence = Math.min(kpA?.confidence ?? 1, kpB?.confidence ?? 1);
        if (kpA && kpB) {
          ctx.beginPath();
          ctx.moveTo(kpA.x * scaleX + offsetX, kpA.y * scaleY + offsetY);
          ctx.lineTo(kpB.x * scaleX + offsetX, kpB.y * scaleY + offsetY);
          ctx.globalAlpha = poseConfidenceAlpha(confidence);
          ctx.stroke();
        }
      });

      keypoints.forEach(kp => {
        ctx.globalAlpha = poseConfidenceAlpha(kp.confidence);
        if (showKeypoints) {
          ctx.beginPath();
          ctx.arc(kp.x * scaleX + offsetX, kp.y * scaleY + offsetY, 3, 0, 2 * Math.PI);
          ctx.fill();
        }
        if (showKeypointLabels) {
          ctx.fillText(kp.name, (kp.x + 4) * scaleX + offsetX, (kp.y - 4) * scaleY + offsetY);
        }
      });
      ctx.globalAlpha = 1;

      // The box and its label frame only the joints the model is fairly sure of.
      if (confident.length < 2) return;
      const xs = confident.map(kp => kp.x);
      const ys = confident.map(kp => kp.y);
      const left = Math.min(...xs) - BOX_PADDING;
      const top = Math.min(...ys) - BOX_PADDING;
      const width = Math.max(...xs) - Math.min(...xs) + BOX_PADDING * 2;
      const height = Math.max(...ys) - Math.min(...ys) + BOX_PADDING * 2;
      const boxLeft = left * scaleX + offsetX;
      const boxTop = top * scaleY + offsetY;
      ctx.strokeRect(boxLeft, boxTop, width * scaleX, height * scaleY);

      const idText = pose.id === null || pose.id === undefined || pose.id === "" ? "" : ` #${pose.id}`;
      drawTrackLabel(ctx, `${pose.label || "pose"}${idText}`, boxLeft, boxTop - 6, color);
    });
  },

  "segmentation": (ctx, canvas, data, video, index, drawContext = {}) => {
    if (!Array.isArray(data?.segments)) return;

    const settings = drawContext.settings || resolveViewerDrawSettings(index, "segmentation");
    const lineWidth = lineWidthFrom(settings);
    const objectStyles = styleLookup(settings.type.objects);
    const overrides = overridesFrom(objectStyles);
    const threshold = settings.type.confidenceThreshold ?? 0;
    const opacity = settings.type.maskOpacity ?? 0.4;
    const showRoi = settings.general.showRoi !== false;
    const applyRoiFiltering = settings.general.applyRoiFiltering !== false;

    const roiPolygons = loadRoiPolygons(index);
    const scale = computeScaleAndOffset(video, canvas);
    const { scaleX, scaleY, offsetX, offsetY } = scale;
    if (showRoi) {
      drawRoiPolygons(ctx, roiPolygons, video, scale, drawContext.frameState);
    }
    if (settings.type.visible === false) return;

    data.segments.forEach(seg => {
      if ((seg.confidence ?? 1) < threshold) return;
      if (seg.mask_format !== "polygon" && seg.mask_format !== "rle") {
        warnDroppedSegment(index, seg.id, 'mask_format must be "polygon" or "rle"');
        return;
      }

      let bbox = Array.isArray(seg.bbox) && seg.bbox.length === 4 ? seg.bbox : null;
      if (seg.mask_format === "polygon") {
        if (!Array.isArray(seg.mask) || seg.mask.length < 3) {
          warnDroppedSegment(index, seg.id, "a polygon mask needs an array of at least three [x, y] points");
          return;
        }
        if (!bbox) bbox = deriveBboxFromPolygon(seg.mask);
      }
      // Polygon bboxes are derived above, so only RLE can still be missing one.
      if (!bbox) {
        warnDroppedSegment(index, seg.id, "an RLE mask needs a bbox as its destination rectangle");
        return;
      }
      if (!passesRoiFilter(bbox, roiPolygons, video, scale, applyRoiFiltering)) return;

      const style = objectStyles[seg.label] || objectStyles.default;
      const color = identityColor(drawContext, index, "class", seg.label, overrides);

      ctx.strokeStyle = color;
      applyLineStyle(ctx, style, lineWidth);
      ctx.font = "14px sans-serif";
      ctx.fillStyle = color;

      if (seg.mask_format === "polygon") {
        const poly = seg.mask;
        ctx.beginPath();
        ctx.moveTo(poly[0][0] * scaleX + offsetX, poly[0][1] * scaleY + offsetY);
        for (let i = 1; i < poly.length; i++) {
          ctx.lineTo(poly[i][0] * scaleX + offsetX, poly[i][1] * scaleY + offsetY);
        }
        ctx.closePath();

        ctx.save();
        ctx.globalAlpha = opacity;
        ctx.fill();
        ctx.restore();
        ctx.stroke();
      } else if (seg.mask_format === "rle") {
        const mask = seg.mask;
        if (!mask || !Array.isArray(mask.size)) {
          warnDroppedSegment(index, seg.id, "mask.size must be an array [mask_h, mask_w]");
          return;
        }
        if (!Array.isArray(mask.counts)) {
          warnDroppedSegment(index, seg.id, "mask.counts must be an array of run lengths, not a compressed byte string");
          return;
        }
        const maskHeight = Math.floor(mask.size[0]);
        const maskWidth = Math.floor(mask.size[1]);
        if (!(maskWidth > 0) || !(maskHeight > 0)) {
          warnDroppedSegment(index, seg.id, `mask.size must be positive, got ${maskHeight}x${maskWidth}`);
          return;
        }
        if (maskWidth * maskHeight > MAX_RLE_MASK_PIXELS) {
          warnDroppedSegment(index, seg.id, `mask is ${maskHeight}x${maskWidth}, over the ${MAX_RLE_MASK_PIXELS} pixel decode buffer limit`);
          return;
        }

        const octx = sharedMaskContext(maskWidth, maskHeight);
        const pixels = sharedMaskPixels(maskWidth * maskHeight);
        decodeRleMaskAlpha(pixels, mask.counts, maskWidth, maskHeight);
        octx.putImageData(new ImageData(pixels, maskWidth, maskHeight), 0, 0);
        octx.save();
        octx.globalCompositeOperation = "source-in";
        octx.fillStyle = color;
        octx.fillRect(0, 0, maskWidth, maskHeight);
        octx.restore();

        ctx.save();
        ctx.globalAlpha = opacity;
        // Masks arrive at mask-head resolution and are stretched over a much larger bbox,
        // so the upscale is interpolated rather than shown as mask-sized blocks.
        ctx.imageSmoothingEnabled = true;
        ctx.drawImage(
          octx.canvas,
          bbox[0] * scaleX + offsetX,
          bbox[1] * scaleY + offsetY,
          bbox[2] * scaleX,
          bbox[3] * scaleY
        );
        ctx.restore();
      }

      if (seg.show_rectangle === true) {
        ctx.strokeRect(bbox[0] * scaleX + offsetX, bbox[1] * scaleY + offsetY, bbox[2] * scaleX, bbox[3] * scaleY);
      }
      const label = `${seg.label} (${Math.round((seg.confidence ?? 1) * 100)}%)`;
      ctx.fillText(label, (bbox[0] + 2) * scaleX + offsetX, (bbox[1] - 6) * scaleY + offsetY);
    });
  },

  "tracking": (ctx, canvas, data, video, index, drawContext = {}) => {
    if (!Array.isArray(data?.tracks)) return;

    const scale = computeScaleAndOffset(video, canvas);
    const { scaleX, scaleY, offsetX, offsetY } = scale;
    const trackHistory = drawContext.trackHistory;
    const settings = drawContext.settings || resolveViewerDrawSettings(index, "tracking");
    const lineWidth = lineWidthFrom(settings);
    const threshold = settings.type.confidenceThreshold ?? 0;
    const historySettings = settings.type.history || {};
    const showTrackHistory = historySettings.enabled !== false;
    const showRoi = settings.general.showRoi !== false;
    const applyRoiFiltering = settings.general.applyRoiFiltering !== false;
    const roiPolygons = loadRoiPolygons(index);
    const visibleTracks = data.tracks.filter((track) => {
      if (!Array.isArray(track?.bbox) || track.bbox.length < 4) return;
      const [x, y, w, h] = track.bbox;
      if (![x, y, w, h].every(Number.isFinite)) return;
      if ((track.confidence ?? 1) < threshold) return;
      return passesRoiFilter([x, y, w, h], roiPolygons, video, scale, applyRoiFiltering);
    });

    if (showRoi) {
      drawRoiPolygons(ctx, roiPolygons, video, scale, drawContext.frameState);
    }
    if (settings.type.visible === false) {
      updateTrackHistory(trackHistory, index, [], drawContext.now || performance.now(), {
        ...historySettings,
        enabled: false
      });
      return;
    }

    // A held message repeats an earlier frame; recording it again would add a stale trail point.
    if (!drawContext.held) {
      updateTrackHistory(trackHistory, index, visibleTracks, drawContext.now || performance.now(), historySettings);
    }

    const activeKeys = new Set(
      visibleTracks
        .filter(track => track.id !== null && track.id !== undefined)
        .map(track => `${index}:${track.id}`)
    );

    // Resolve each id once per frame, so a track's trail and box always agree even
    // when the allocator has to share slots above the palette size.
    const frameColors = new Map();
    const trackColor = (trackId) => {
      if (trackId === null || trackId === undefined) return identityColor(drawContext, index, "track", trackId);
      const key = String(trackId);
      if (!frameColors.has(key)) frameColors.set(key, identityColor(drawContext, index, "track", trackId));
      return frameColors.get(key);
    };

    if (showTrackHistory && trackHistory) {
      trackHistory.forEach((entry, key) => {
        if (Number(key.split(":")[0]) !== index) return;
        const trackId = key.substring(key.indexOf(":") + 1);
        drawTrackHistoryPath(ctx, entry.points, scale, trackColor(trackId), activeKeys.has(key) ? 0.72 : 0.35, lineWidth);
      });
    }

    visibleTracks.forEach((track) => {
      const [x, y, w, h] = track.bbox;
      const color = trackColor(track.id);
      const left = x * scaleX + offsetX;
      const top = y * scaleY + offsetY;
      const width = w * scaleX;
      const height = h * scaleY;
      ctx.strokeStyle = color;
      ctx.fillStyle = color;
      ctx.lineWidth = lineWidth;
      ctx.setLineDash([]);
      ctx.strokeRect(left, top, width, height);

      const confidence =
        typeof track.confidence === "number" ? ` (${Math.round(track.confidence * 100)}%)` : "";
      const idText = track.id === null || track.id === undefined || track.id === "" ? "" : ` #${track.id}`;
      const label = `${track.label || "track"}${idText}${confidence}`;
      drawTrackLabel(ctx, label, left, top - 6, color);
    });
  }
};

// Exposed for frontend/src/viewer/rleMask.test.js.
window.decodeRleMaskAlpha = decodeRleMaskAlpha;
