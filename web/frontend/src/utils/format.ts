// Parse the date string by hand, not with new Date(): it carries no real UTC offset.
export function formatDate(dateStr: string | null | undefined): string {
  if (!dateStr) return 'N/A';

  const match = /^(\d{4}-\d{2}-\d{2})(?:T(\d{2}):(\d{2}))?/.exec(dateStr);
  if (!match) return 'N/A';
  const [, datePart, hh, mm] = match;

  const date = new Date(`${datePart}T00:00:00Z`);
  if (isNaN(date.getTime())) return 'N/A';
  const formattedDate = date.toLocaleDateString('en-US', {
    year: 'numeric',
    month: 'short',
    day: 'numeric',
    timeZone: 'UTC',
  });

  // No time component, or a "00:00" that's typically just the DB's midnight
  // placeholder for a date that was never given a time — either way, there's
  // no real time of day to show.
  if (!hh || (hh === '00' && mm === '00')) {
    return formattedDate;
  }

  return `${formattedDate}, ${hh}:${mm}`;
}
