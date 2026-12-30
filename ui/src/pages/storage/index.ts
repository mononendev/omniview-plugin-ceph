import { IMAGE_PAGE, IMAGES_PAGE, S3_BUCKET_PAGE, S3_BUCKETS_PAGE, S3_USER_PAGE, S3_USERS_PAGE } from '../../kinds/storage';
import { bucketDetailPage, bucketsPage } from './buckets';
import { imageDetailPage, imagesPage } from './images';
import { userDetailPage, usersPage } from './users';

/** The pages of the storage explorer, by the ids that the sidebar and the links open. */
export const STORAGE_PAGES = {
  [IMAGES_PAGE]: imagesPage,
  [IMAGE_PAGE]: imageDetailPage,
  [S3_BUCKETS_PAGE]: bucketsPage,
  [S3_BUCKET_PAGE]: bucketDetailPage,
  [S3_USERS_PAGE]: usersPage,
  [S3_USER_PAGE]: userDetailPage,
} as const;
