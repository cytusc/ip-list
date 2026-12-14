import { Suspense } from "react";
import { PreferredRoutes } from "@/components/preferred-routes";

export default function Page() {
  return <Suspense><PreferredRoutes profiles /></Suspense>;
}
