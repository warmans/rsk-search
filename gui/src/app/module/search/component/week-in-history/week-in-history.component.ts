import { Component, EventEmitter, OnDestroy } from '@angular/core';
import { SearchAPIClient } from 'lib/api-client/services/search';
import { takeUntil } from 'rxjs/operators';
import { RskShortTranscript, RskTranscriptList } from 'lib/api-client/models';
import { RouterLink } from '@angular/router';
import { DatePipe } from '@angular/common';
import { Eq, Or } from 'lib/filter-dsl/filter';
import { Str } from 'lib/filter-dsl/value';
import { episodesReleasedThisWeek } from 'lib/release-week';
import { AudioService, PlayerState, Status } from '../../../core/service/audio/audio.service';
import { EpisodeSummaryComponent } from '../episode-summary/episode-summary.component';
import { LoadingSpinnerComponent } from '../../../shared/component/loading-spinner/loading-spinner.component';

// Only this many synopsis entries are previewed for the featured episode.
const FEATURED_SYNOPSIS_LIMIT = 5;

@Component({
  selector: 'app-week-in-history',
  templateUrl: './week-in-history.component.html',
  styleUrls: ['./week-in-history.component.scss'],
  imports: [RouterLink, DatePipe, LoadingSpinnerComponent, EpisodeSummaryComponent],
})
export class WeekInHistoryComponent implements OnDestroy {
  loading: boolean[] = [];

  featured: RskShortTranscript;
  featuredTruncated: boolean = false;
  others: RskShortTranscript[] = [];

  playingId: string;

  private destroy$ = new EventEmitter<void>();

  constructor(
    private apiClient: SearchAPIClient,
    private audioService: AudioService,
  ) {
    this.audioService.status.pipe(takeUntil(this.destroy$)).subscribe((status: Status) => {
      const playingId = status.state === PlayerState.playing ? status.audioID : undefined;
      if (playingId !== this.playingId) {
        this.playingId = playingId;
      }
    });
    this.load();
  }

  ngOnDestroy(): void {
    this.destroy$.next();
    this.destroy$.complete();
  }

  canPlay(episode: RskShortTranscript): boolean {
    return !!episode.media?.audio && !episode.media.audioRestricted;
  }

  isPlaying(episode: RskShortTranscript): boolean {
    return this.playingId === episode.shortId;
  }

  toggleEpisode(episode: RskShortTranscript) {
    this.audioService.setAudioSrcFromEpisodeName(episode.shortId, episode.name);
    this.audioService.toggleAudio();
  }

  episodeLabel(episode: RskShortTranscript): string {
    return episode.name ? `${episode.shortId} - ${episode.name}` : episode.shortId;
  }

  coverUrl(episode: RskShortTranscript): string {
    return episode.metadata?.['cover_art_url'] || `/assets/cover/${episode.publication}-s${episode.series}.jpg`;
  }

  private load() {
    this.loading.push(true);
    this.apiClient
      .listTranscripts({
        // Only the weekly shows are considered, which are the publications listed in the server's episode date map.
        filter: Or(Eq('publication_type', Str('radio')), Eq('publication_type', Str('podcast'))).print(),
      })
      .pipe(takeUntil(this.destroy$))
      .subscribe((res: RskTranscriptList) => {
        const [first, ...rest] = episodesReleasedThisWeek(res.episodes || [], new Date());
        this.others = rest;
        this.featured = first && { ...first, synopsis: (first.synopsis || []).slice(0, FEATURED_SYNOPSIS_LIMIT) };
        this.featuredTruncated = (first?.synopsis || []).length > FEATURED_SYNOPSIS_LIMIT;
      })
      .add(() => {
        this.loading.pop();
      });
  }
}
