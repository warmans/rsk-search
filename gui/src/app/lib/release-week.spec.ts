import { describe, expect, it } from 'vitest';
import { RskShortTranscript } from './api-client/models';
import { episodesReleasedThisWeek, parseReleaseDate } from './release-week';

function episode(id: string, releaseDate?: string, overrides: Partial<RskShortTranscript> = {}): RskShortTranscript {
  const [, publication, series, ep] = id.match(/^([a-z0-9]+)-S(\d+)E(\d+)$/);
  return {
    id: `ep-${id}`,
    shortId: id,
    publication: publication,
    series: parseInt(series),
    episode: parseInt(ep),
    releaseDate: releaseDate,
    ...overrides,
  };
}

describe('parseReleaseDate', () => {
  it('reads the release date as a calendar date', () => {
    const date = parseReleaseDate('2001-01-01');
    expect(date.getFullYear()).toBe(2001);
    expect(date.getMonth()).toBe(0);
    expect(date.getDate()).toBe(1);
  });

  it.each([undefined, '', 'not-a-date'])('returns null for unusable value %s', (releaseDate) => {
    expect(parseReleaseDate(releaseDate)).toBeNull();
  });
});

describe('episodesReleasedThisWeek', () => {
  it('shows an episode released in the first week of January 2001 during the first week of January', () => {
    const episodes = [episode('xfm-S0E11', '2001-01-01'), episode('xfm-S1E08', '2002-01-12')];

    expect(episodesReleasedThisWeek(episodes, new Date(2027, 0, 5))).toEqual([episodes[0]]);
  });

  it('returns every matching year, oldest first', () => {
    const episodes = [
      episode('podcast-S1E04', '2005-12-26'),
      episode('xfm-S2E19', '2002-12-28'),
      episode('bbc2-S1E02', '2005-12-31'),
      episode('xfm-S3E09', '2003-12-27'),
      episode('podcast-S4E03', '2006-12-25'),
    ];

    expect(episodesReleasedThisWeek(episodes, new Date(2026, 11, 25))).toEqual([episodes[1], episodes[3], episodes[0], episodes[2], episodes[4]]);
  });

  it('breaks date ties by series, then episode', () => {
    const episodes = [episode('podcast-S5E03', '2008-09-15'), episode('podcast-S5E01', '2008-09-15'), episode('podcast-S5E02', '2008-09-15')];

    expect(episodesReleasedThisWeek(episodes, new Date(2026, 8, 14))).toEqual([episodes[1], episodes[2], episodes[0]]);
  });

  it('ignores episodes without a usable release date', () => {
    const episodes = [episode('xfm-S2E19'), episode('xfm-S3E09', ''), episode('xfm-S1E08', 'rubbish'), episode('podcast-S4E03', '2006-12-25')];

    expect(episodesReleasedThisWeek(episodes, new Date(2026, 11, 25))).toEqual([episodes[3]]);
  });

  it('ignores episodes released in the current week or later', () => {
    const episodes = [episode('new-S1E02', '2027-12-27'), episode('new-S1E01', '2026-12-22'), episode('xfm-S2E19', '2002-12-28')];

    expect(episodesReleasedThisWeek(episodes, new Date(2026, 11, 25))).toEqual([episodes[2]]);
  });

  it('follows ISO week-year boundaries at the turn of the year', () => {
    const episodes = [episode('guide-S1E01', '2008-12-31'), episode('podcast-S1E04', '2005-12-26'), episode('xfm-S0E10', '1999-01-01')];
    const tuesdayBeforeNewYear = new Date(2026, 11, 29);

    // 2008-12-31 is week 1 of 2009 and 1999-01-01 is week 53 of 1998.
    expect(episodesReleasedThisWeek(episodes, new Date(2026, 11, 22))).toEqual([episodes[1]]);
    expect(episodesReleasedThisWeek(episodes, tuesdayBeforeNewYear)).toEqual([episodes[2]]);
    expect(episodesReleasedThisWeek(episodes, new Date(2027, 0, 4))).toEqual([episodes[0]]);
  });

  it('ignores best-of episodes', () => {
    const bestof = episode('xfm-S2E19', '2002-12-28', { bestof: true });
    const regular = episode('xfm-S3E09', '2003-12-27', { bestof: false });

    expect(episodesReleasedThisWeek([bestof, regular], new Date(2026, 11, 25))).toEqual([regular]);
  });

  it('returns nothing when the only episode released this week is a best-of', () => {
    expect(episodesReleasedThisWeek([episode('xfm-S2E19', '2002-12-28', { bestof: true })], new Date(2026, 11, 25))).toEqual([]);
  });

  it('returns nothing when no episode was released this week', () => {
    expect(episodesReleasedThisWeek([episode('xfm-S1E08', '2002-01-12')], new Date(2026, 11, 25))).toEqual([]);
  });
});
