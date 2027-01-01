/**
 * The name of a Function for an export: placeOrder is place-order, HTMLToPdf is
 * html-to-pdf, and cleanUp in the group admin is admin-clean-up.
 */
export function functionName(exported: string): string {
  return exported
    .replace(/([a-z0-9])([A-Z])/g, "$1-$2")
    .replace(/([A-Z])([A-Z][a-z])/g, "$1-$2")
    .replace(/[._$]+/g, "-")
    .replace(/-{2,}/g, "-")
    .replace(/^-+|-+$/g, "")
    .toLowerCase();
}
