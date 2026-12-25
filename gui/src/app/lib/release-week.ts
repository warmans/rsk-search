import { getISOWeek, parseISO, startOfISOWeek } from 'date-fns';
import { RskShortTranscript } from './api-client/models';

/**
 * Release dates are YYYY-MM-DD and must be read as calendar dates in local time. Handing them to
 * the Date constructor treats them as UTC midnight, which is the previous day west of GMT.
 */
export function parseReleaseDate(releaseDate?: string): Date | null {
  if (!releaseDate) {
    return null;
  }
  const date = parseISO(releaseDate);
  return isNaN(date.getTime()) ? null : date;
}

/**
 * Episodes first released in the same ISO week of the year as `now`, but in an earlier week,
 * oldest first. Best-of episodes are excluded.
 *
 * The ISO week-year starts on the first Monday of the year that contains a Thursday, so an
 * episode released in late December can belong to week 1 of the following year.
 */
export function episodesReleasedThisWeek(episodes: RskShortTranscript[], now: Date): RskShortTranscript[] {
  const week = getISOWeek(now);
  const pastCutoff = startOfISOWeek(now).getTime();
  return episodes
    .filter((episode) => !episode.bestof)
    .map((episode) => ({ episode, released: parseReleaseDate(episode.releaseDate) }))
    .filter(({ released }) => released !== null && released.getTime() < pastCutoff && getISOWeek(released) === week)
    .map(({ episode }) => episode)
    .sort(compareByReleaseDate);
}

function compareByReleaseDate(a: RskShortTranscript, b: RskShortTranscript): number {
  const aReleased = parseReleaseDate(a.releaseDate);
  const bReleased = parseReleaseDate(b.releaseDate);
  if (aReleased && bReleased && aReleased.getTime() !== bReleased.getTime()) {
    return aReleased.getTime() - bReleased.getTime();
  }
  // Break date ties (or missing dates) by season, then episode.
  return a.series - b.series || a.episode - b.episode;
}
