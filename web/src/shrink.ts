// Phone photos are 3–12 MB at 4000+ px; Claude scales images down to well
// under 2000 px anyway. Shrinking them here first makes an upload over a slow
// remote link take seconds instead of a minute, with no visible difference.

export const MAX_EDGE = 2000;
const SKIP_BELOW = 400 * 1024; // small files go as they are

/** Returns a smaller copy of a large photo or screenshot, else the file itself. */
export async function shrinkImage(f: File): Promise<File> {
  if (!/^image\/(jpeg|png|webp)$/.test(f.type) || f.size < SKIP_BELOW || typeof createImageBitmap !== "function") return f;
  let bmp: ImageBitmap | undefined;
  try {
    bmp = await createImageBitmap(f);
    const scale = MAX_EDGE / Math.max(bmp.width, bmp.height);
    if (scale >= 1) return f;
    const w = Math.round(bmp.width * scale);
    const h = Math.round(bmp.height * scale);
    const canvas = document.createElement("canvas");
    canvas.width = w;
    canvas.height = h;
    const ctx = canvas.getContext("2d");
    if (!ctx) return f;
    ctx.imageSmoothingQuality = "high";
    ctx.drawImage(bmp, 0, 0, w, h);
    // screenshots stay PNG (sharp text); photos become JPEG
    const png = f.type === "image/png";
    const blob = await new Promise<Blob | null>((res) => canvas.toBlob(res, png ? "image/png" : "image/jpeg", 0.9));
    if (!blob || blob.size >= f.size) return f;
    const name = png ? f.name : f.name.replace(/\.(jpe?g|webp)$/i, "") + ".jpg";
    return new File([blob], name || (png ? "image.png" : "image.jpg"), { type: blob.type });
  } catch {
    return f; // undecodable here: let Claude have the original
  } finally {
    bmp?.close();
  }
}
